// SPDX-License-Identifier: AGPL-3.0-only

import { timestampMs } from "@bufbuild/protobuf/wkt";
import {
  type Change,
  ChangeState,
  FieldOp,
  type HostAccess,
  HostAccessKind,
  type HostPanel,
  type HostUnit,
  IngressChange,
  type Intent,
  IntentKind,
  type Plan,
  PlanAction,
  type PlannedResource,
  type PlanStep,
  ProviderAction,
  type RestorePlan,
  type ServerPlan,
  type StepProgress,
  StepState,
  SystemServiceAction,
} from "@dockwell/api";
import type { PlanAction as DiffAction, PlanKind, PlanResource } from "@dockwell/ui";

import type { FieldRows } from "./fields";

/** The limits a container can change in place, for as long as it goes on having them. */
const IN_PLACE_LIMITS: ReadonlySet<string> = new Set([
  "resources.cpus",
  "resources.memory",
  "resources.memory_reservation",
]);

/** How PlanDiff draws each of the plan's actions that change something. */
const ACTIONS: Readonly<Record<Exclude<PlanAction, PlanAction.NONE>, DiffAction>> = {
  [PlanAction.UNSPECIFIED]: "update",
  [PlanAction.CREATE]: "create",
  [PlanAction.UPDATE]: "update",
  [PlanAction.REPLACE]: "replace",
  [PlanAction.DELETE]: "destroy",
};

/** A plan that restarts what it's about, which changes no spec, so it has nothing to undo or go back to. */
export function restarts(plan: Plan | undefined): boolean {
  return (plan?.servers ?? []).some((s) => s.steps.some((step) => step.restart !== ""));
}

/** Whether a plan installs a server's updates (ADR 0064): as good as root, and with no undo. */
export function installs(plan: Plan | undefined): boolean {
  return (plan?.servers ?? []).some((s) => s.steps.some((step) => step.install !== undefined));
}

/** The action a plan takes on a system service, for a server's host (ADR 0082), if it takes one. */
export function unitOf(plan: Plan | undefined): HostUnit | undefined {
  for (const s of plan?.servers ?? []) {
    for (const step of s.steps) if (step.unit) return step.unit;
  }
  return plan?.resources.find((r) => r.unit)?.unit;
}

/** What a plan does to the panel an import came from, for a server's host (ADR 0089), if it stops or starts one. */
export function panelOf(plan: Plan | undefined): HostPanel | undefined {
  for (const s of plan?.servers ?? []) {
    for (const step of s.steps) if (step.panel) return step.panel;
  }
  return plan?.resources.find((r) => r.panel)?.panel;
}

/** Whether a plan starts a panel or its proxy again, which puts back a stop and has no undo of its own. */
export function panelStartsAgain(plan: Plan | undefined): boolean {
  return panelOf(plan)?.start === true;
}

/** Whether a plan acts on a system service and has no undo: a restart or a reload puts nothing back. */
export function unitWithoutUndo(plan: Plan | undefined): boolean {
  const unit = unitOf(plan);
  return (
    unit !== undefined && (unit.action === SystemServiceAction.RESTART || unit.action === SystemServiceAction.RELOAD)
  );
}

/** A plan that reboots a server, for its host (ADR 0064). */
export function reboots(plan: Plan | undefined): boolean {
  return (plan?.servers ?? []).some((s) => s.steps.some((step) => step.reboot !== undefined));
}

/** A cleanup plan's steps are the whole plan and have no undo. */
export function cleansDocker(plan: Plan | undefined): boolean {
  return (
    !!plan?.resources.length &&
    plan.resources.every(
      (item) =>
        item.dockerMaintenance !== undefined &&
        !item.dockerMaintenance.imageAction &&
        !item.dockerMaintenance.lifecycle &&
        !item.dockerMaintenance.networkMove,
    )
  );
}

/** A plan that moves a network out of its server's fleet range (#1060): the move, or undefined. */
export function dockerNetworkMove(plan: Plan | undefined) {
  return plan?.resources.find((resource) => resource.dockerMaintenance?.networkMove)?.dockerMaintenance?.networkMove;
}

export function dockerLifecycle(plan: Plan | undefined) {
  return plan?.resources.find((resource) => resource.dockerMaintenance?.lifecycle)?.dockerMaintenance?.lifecycle;
}

export function dockerImageAction(plan: Plan | undefined) {
  return plan?.resources.find((resource) => resource.dockerMaintenance?.imageAction)?.dockerMaintenance?.imageAction;
}

export function dockerImagePasskey(plan: Plan | undefined): boolean {
  const action = dockerImageAction(plan);
  if (action?.push) return true;
  const binding = action?.bindings[0];
  if (!action || !binding?.imageId || action.pull?.reference.includes("@")) return false;
  if (action.tag) return action.tag.sourceKey?.imageId !== binding.imageId;
  // A proved match of the index or manifest returns without a plan. The
  // classic store can still have a digest to fetch under the same config ID.
  return (
    binding.local?.configDigest !== binding.imageId || binding.local.configDigest !== action.descriptor?.configDigest
  );
}

export function resumesDockerCleanup(plan: Plan | undefined): boolean {
  return !!plan?.resources.some((item) => item.dockerMaintenance?.resumeCleanupToken);
}

/** A step that starts what's there and isn't running, so nothing serves while it does. */
export function startsStopped(step: PlanStep): boolean {
  return step.changes.some((c) => c.path === "state" && c.to === "running");
}

/** A step that changes a route on a proxy that stays up, which reloads it. A rollout doesn't. */
export function reloadsProxy(step: PlanStep): boolean {
  if (step.resource?.kind !== "route" || step.action === PlanAction.NONE) return false;
  const change = step.ingress?.change;
  return (
    change !== IngressChange.STARTS &&
    change !== IngressChange.STOPS &&
    change !== IngressChange.RESTARTS &&
    change !== IngressChange.RESTORES_SIGN_IN
  );
}

/**
 * The kind PlanDiff draws a resource of the API's kind as; one it doesn't know
 * takes its word from kindLabel. A service is an app, the one word people see
 * for it everywhere.
 */
export function diffKind(kind: string): PlanKind {
  switch (kind) {
    case "service":
      return "app";
    case "project":
    case "environment":
    case "container":
    case "volume":
    case "network":
    case "route":
    case "secret":
    case "variable":
      return kind;
    case "firewall.rule":
      return "firewall";
  }
  return "resource";
}

/** A resource's kind as a word, for a kind that isn't known yet: "ssl.certificate" reads "ssl certificate". */
export function kindWord(kind: string): string {
  return kind.replace(/[._]+/g, " ");
}

/** The resources a plan changes: one it leaves as it is isn't one, as the plan's summary doesn't count it. */
/** What a plan says it sets a field of what it plans to. */
export function changeTo(planned: PlannedResource, path: string): string | undefined {
  return planned.changes.find((c) => c.path === path)?.to;
}

/** The domain a planned route sends, from what the plan sets, or takes away. */
export function routeDomain(planned: PlannedResource, side: "from" | "to" = "to"): string | undefined {
  const domain = planned.changes.find((c) => c.path === "domain");
  return domain?.[side] || domain?.[side === "to" ? "from" : "to"] || undefined;
}

/** A planned route's domain and path, as people read them. */
export function routeWhereOf(planned: PlannedResource): string | undefined {
  const domain = routeDomain(planned);
  if (!domain) return undefined;
  const path = planned.changes.find((c) => c.path === "path");
  return `${domain}${path?.to || path?.from || ""}`;
}

/** A cloud provider's connection by the name the product gives it, such as Hetzner Cloud (ADR 0125, ADR 0146). */
const CLOUD_PROJECTS: Record<string, string> = {
  hetzner: "Hetzner Cloud",
  digitalocean: "DigitalOcean",
  vultr: "Vultr",
};

export function cloudProjectName(name: string): string {
  return CLOUD_PROJECTS[name] ?? name;
}

/**
 * What a person calls what a plan changes: a route's domain, which they typed, not the name made from it, a
 * server's host by its server's name, from serverName where it's known (ADR 0091), and a cloud provider's
 * connection by the provider's name.
 */
export function shownName(
  planned: PlannedResource | undefined,
  serverName?: (id: string) => string | undefined,
): string {
  if (!planned) return "";
  if (planned.resource?.kind === "route") return routeWhereOf(planned) ?? planned.resource.name;
  if (planned.resource?.kind === "server.host") return serverName?.(planned.resource.scope) ?? planned.resource.name;
  if (planned.resource?.kind === "cloud.project") return cloudProjectName(planned.resource.name);
  // A database's external rule goes by what it's for, such as "External access to db, allow", not
  // its name made from the database's ID (#849's L5).
  if (planned.resource?.kind === "firewall.rule" && /^external-[0-9a-z]+-(allow|deny)$/.test(planned.resource.name)) {
    const comment = planned.changes.find((c) => c.path === "comment");
    return comment?.to || comment?.from || planned.resource.name;
  }
  return planned.resource?.name ?? "";
}

/** The servers a change of labels alone is on, by name, as its plan says (ADR 0091); empty for any other plan. */
export function labelsOnly(plan: Plan | undefined): string[] {
  return plan?.notes.find((n) => n.reason === "labels_only")?.names ?? [];
}

/**
 * Whether the server keeps the data a step removes, so undoing it brings the data back: a deleted
 * volume or SQL database (database.logical / database.user) stays backed up on its server for 7 days
 * before it goes (ADR 0036). Anything else that destroys data is gone at once.
 */
export function keepsData(step: Pick<PlanStep, "destroysData" | "action" | "resource">): boolean {
  const kind = step.resource?.kind;
  return (
    step.destroysData &&
    step.action === PlanAction.DELETE &&
    (kind === "volume" || kind === "database.logical" || kind === "database.user")
  );
}

/** Whether a step removes data that nothing brings back. */
export function losesData(step: Pick<PlanStep, "destroysData" | "action" | "resource">): boolean {
  return step.destroysData && !keepsData(step);
}

export function changing(plan: Plan | undefined): PlannedResource[] {
  return (plan?.resources ?? []).filter((r) => r.action !== PlanAction.NONE);
}

/**
 * Whether an access is a reviewed decision about DNS records or a certificate at a
 * provider: taking a record on, or what a DNS provider move gives up (ADR 0104, ADR
 * 0138). It asks for a passkey, but runs nothing on a server.
 */
export function dnsConsent(kind: HostAccessKind): boolean {
  switch (kind) {
    case HostAccessKind.CLOUDFLARE_TAKEOVER:
    case HostAccessKind.DNS_HAND_OVER:
    case HostAccessKind.DNS_MOVE_DELETE:
    case HostAccessKind.DNS_KEPT_COPY:
    case HostAccessKind.DNSSEC_OFF:
    case HostAccessKind.CERTIFICATE_PROOF:
    case HostAccessKind.DNS_CANCEL_DELETE:
    case HostAccessKind.DNS_DROP_DELETE:
    case HostAccessKind.DNS_REMOVAL_DELETE:
    case HostAccessKind.DNS_TAKE_BACK:
    case HostAccessKind.DNS_UNPROXY:
      return true;
    default:
      return false;
  }
}

/** True for what is as good as root on the server, as the plan says, and always for Docker's socket and the server's network. */
export function asGoodAsRoot(access: HostAccess): boolean {
  // A decision about DNS records asks for a passkey as root does, but runs nothing
  // on a server, so it reads as itself, not as root (ADR 0104, section 5).
  if (dnsConsent(access.kind)) return false;
  return (
    access.sameAsRoot || access.kind === HostAccessKind.DOCKER_SOCKET || access.kind === HostAccessKind.HOST_NETWORK
  );
}

/** What a change is for, when the method that proposed it said. */
export function intentOf(plan: Plan | undefined): Intent | undefined {
  const intent = plan?.intent;
  return intent && intent.kind !== IntentKind.UNSPECIFIED ? intent : undefined;
}

/** The order a person reads a plan in: what is at risk, then what runs, the app with a way in first, then the rest. */
function readingOrder(resource: PlanResource, planned: PlannedResource | undefined): number {
  if (resource.changes?.some((c) => c.tone === "critical" || c.tone === "warning")) return 0;
  if (!planned || !runs(planned)) return 3;
  return planned.changes.some((c) => /(^|\.)ports\[/.test(c.path)) ? 1 : 2;
}

/**
 * A plan's resources as PlanDiff shows them: each one's action, and its field
 * changes as rows that say what they mean, in the order a person reads them. A
 * sensitive field says it changed and never what it holds, which the API blanks
 * anyway. What the plan says it is for names the row: a deploy recreates a
 * container, which is how it is done and no news to whoever deployed, so it
 * counts as an update and the downtime says the rest.
 */
/** The tunnel a route's steps at Cloudflare go through, by name: a rule's tunnel, or the one its record points at. */
function tunnelOf(steps: readonly PlanStep[]): string | undefined {
  for (const s of steps) {
    const p = s.provider;
    if (!p) continue;
    const named = /^CNAME to (.+)'s tunnel/.exec(p.to);
    if (named) return named[1];
    if (
      p.action === ProviderAction.ADD_RULE ||
      p.action === ProviderAction.TAKE_ON_RULE ||
      p.action === ProviderAction.MOVE_RULE
    ) {
      return p.target;
    }
  }
  return undefined;
}

export function diffResources(
  plan: Plan | undefined,
  rows: FieldRows,
  options: {
    expanded?: boolean;
    tag?: (intent: Intent) => string;
    /** What a removal's row says of what it lets go of, by the resource's kind (#800). */
    letsGo?: (kind: string) => string;
    serverName?: (id: string) => string | undefined;
    /** A word for a resource its kind's doesn't fit, such as "database" for a service that runs one (#798). */
    kindLabel?: (resource: PlannedResource) => string | undefined;
    /** A note for a single-database restore or dump import step on a volume. */
    restoreNote?: (restore: RestorePlan) => string;
  } = {},
): PlanResource[] {
  const intent = intentOf(plan);
  const maybe = ifNewerIn(plan);
  const routes = new Map(plan?.resources.filter((r) => r.resource?.kind === "route").map((r) => [r.id, r]));
  const shown = changing(plan).map((resource) => {
    const kind = resource.resource?.kind ?? "";
    const steps = (plan?.servers ?? []).flatMap((s) => s.steps).filter((s) => s.resourceId === resource.id);
    const changes = rows({
      kind,
      drainFacts:
        kind === "drain"
          ? plan?.notes.filter(
              (n) =>
                (n.reason === "drain_service" || n.reason === "drain_stop") &&
                n.names.length >= 3 &&
                n.resource?.name === resource.resource?.name &&
                n.resource?.scope === resource.resource?.scope,
            )
          : undefined,
      tunnel: tunnelOf(steps),
      routeName: (id, side) => {
        const route = routes.get(id);
        return route && routeDomain(route, side);
      },
      changes:
        kind === "firewall.policy"
          ? resource.changes.filter((field) => field.path !== "ufw_evidence")
          : resource.changes,
      scheduleZone: resource.updateSchedule?.serverTimeZone,
      hostAccess: resource.hostAccess,
      keptPaths: [...new Set(steps.flatMap((s) => s.keptPaths))],
      destroysData: steps.some(losesData),
      keepsData: steps.some(keepsData),
      restores: steps.some((s) => s.restore !== undefined && !s.restore.intoNew),
      fills: steps.some((s) => s.restore?.intoNew === true),
      storage: resource.storage,
      storageBefore: resource.storageBefore,
      reads: resource.reads,
      readsBefore: resource.readsBefore,
      sets: resource.sets,
      setsBefore: resource.setsBefore,
      needs: resource.needs,
      needsBefore: resource.needsBefore,
    });
    const out: PlanResource = {
      id: resource.id,
      action: ACTIONS[resource.action as Exclude<PlanAction, PlanAction.NONE>],
      kind: diffKind(kind),
      name:
        kind === "updates.schedule"
          ? (options.serverName?.(resource.resource?.scope ?? "") ??
            plan?.servers.find((s) => s.serverId === resource.resource?.scope)?.serverName ??
            resource.resource?.scope ??
            resource.id)
          : shownName(resource, options.serverName) || resource.id,
      changes,
    };
    if (diffKind(kind) === "resource") out.kindLabel = rows.kindWord?.(kind) ?? kindWord(kind);
    const label = options.kindLabel?.(resource);
    if (label) out.kindLabel = label;
    const oneRestore = steps.find((s) => s.restore?.databaseName)?.restore;
    if (oneRestore) {
      out.name = oneRestore.databaseName;
      out.kind = "resource";
      out.kindLabel = rows.kindWord?.("database.logical") ?? "database";
      out.action = "update";
      if (options.restoreNote) out.note = options.restoreNote(oneRestore);
    }
    if (maybe.has(resource.id)) out.ifNewer = true;
    if (steps.some((s) => s.restart !== "")) out.restart = true;
    if (intent?.resourceId === resource.id && resource.action !== PlanAction.DELETE) {
      out.action = "update";
      if (options.tag) out.note = options.tag(intent);
    }
    // What a removal lets go of on its server takes no step there: it stays as it is (ADR 0090).
    if (resource.letsGo && options.letsGo) out.note = options.letsGo(kind);
    // What is at risk is never folded away, as what a plan deletes otherwise starts.
    if (changes.some((c) => c.tone === "critical" || c.tone === "warning")) out.expanded = true;
    if (options.expanded !== undefined) out.expanded = options.expanded;
    return { out, resource };
  });
  return shown
    .map(({ out, resource }, at) => ({ out, at, rank: readingOrder(out, resource) }))
    .sort((a, b) => a.rank - b.rank || a.at - b.at)
    .map(({ out }) => out);
}

/** What a plan makes that only matters to what runs in it. */
const PLUMBING: ReadonlySet<string> = new Set(["project", "environment", "network", "volume"]);

/** What comes along with a plan's apps, for one row that says so. */
export interface Fold {
  /** The rows left to show. */
  shown: PlanResource[];
  /** The rows the fold holds. */
  folded: PlanResource[];
  /** What it says of them. */
  project: string;
  environment: string;
  networks: number;
  volumes: number;
}

/**
 * A plan's rows with what it only makes for its apps folded away, when it has
 * apps to lead with. What is at risk stays on show, and so does anything changed
 * or deleted, which is news. An environment that comes with a new project isn't
 * shown at all: they stay out of sight until there is a second (ADR 0026).
 */
export function foldPlumbing(plan: Plan | undefined, resources: PlanResource[]): Fold {
  const fold: Fold = { shown: resources, folded: [], project: "", environment: "", networks: 0, volumes: 0 };
  const all = changing(plan);
  if (!all.some(runs)) return fold;
  const byId = new Map(all.map((r) => [r.id, r]));
  const makes = (r: PlanResource) => {
    const planned = byId.get(r.id);
    return (
      planned?.action === PlanAction.CREATE &&
      PLUMBING.has(planned.resource?.kind ?? "") &&
      !r.changes?.some((c) => c.tone === "critical" || c.tone === "warning")
    );
  };
  const madeProject = resources.some((r) => makes(r) && byId.get(r.id)?.resource?.kind === "project");
  const quiet = (r: PlanResource) => madeProject && makes(r) && byId.get(r.id)?.resource?.kind === "environment";
  fold.shown = resources.filter((r) => !makes(r));
  fold.folded = resources.filter((r) => makes(r) && !quiet(r));
  for (const r of fold.folded) {
    switch (byId.get(r.id)?.resource?.kind) {
      case "project":
        fold.project = r.name;
        break;
      case "environment":
        fold.environment = r.name;
        break;
      case "network":
        fold.networks += 1;
        break;
      case "volume":
        fold.volumes += 1;
        break;
    }
  }
  return fold;
}

/** The project a plan brings to life, which is what you called it, when its apps are many. */
export function madeProject(plan: Plan | undefined): string {
  const made = changing(plan).find((r) => r.resource?.kind === "project" && r.action === PlanAction.CREATE);
  return made?.resource?.name ?? "";
}

function durationMs(d: { seconds: bigint; nanos: number } | undefined): number {
  return d ? Number(d.seconds) * 1000 + d.nanos / 1e6 : 0;
}

/** The longest any one server is down for, in ms: each server's steps run one at a time, servers side by side. */
export function longestDowntime(servers: readonly ServerPlan[]): number {
  let longest = 0;
  for (const server of servers) longest = Math.max(longest, durationMs(server.downtime));
  return longest;
}

/** The longest any one server may take to be healthy again, in ms. */
export function longestUntilHealthy(servers: readonly ServerPlan[]): number {
  let longest = 0;
  for (const server of servers) longest = Math.max(longest, durationMs(server.untilHealthy));
  return longest;
}

/** The first characters of a plan's fingerprint, which a person types to confirm a destructive plan. */
export function shortFingerprint(plan: Plan | undefined): string {
  return (plan?.fingerprint ?? "").slice(0, 8);
}

/** True for a change that is over: applied, failed or discarded. */
export function isFinal(change: Change): boolean {
  return (
    change.state === ChangeState.APPLIED ||
    change.state === ChangeState.FAILED ||
    change.state === ChangeState.DISCARDED
  );
}

/**
 * True while a change can still be undone: applied, not undone already, and
 * within its undo window. A rollback is Dockwell's own repair, which undoing
 * would only break again, so it offers none.
 */
export function canUndo(change: Change | undefined, now: number): boolean {
  if (!change || change.state !== ChangeState.APPLIED || change.undoneBy !== "" || change.rollback) return false;
  return change.undoDeadline !== undefined && timestampMs(change.undoDeadline) > now;
}

/** What runs: a service or a container, which is live once applied, or stops if deleted. */
export function runs(resource: PlannedResource): boolean {
  const kind = resource.resource?.kind;
  return kind === "service" || kind === "container";
}

/** What a plan leaves running, as what is live once it has applied. */
export function goesLive(plan: Plan | undefined): PlannedResource[] {
  return changing(plan).filter((r) => runs(r) && r.action !== PlanAction.DELETE);
}

/** What a plan stops for good: what runs, and is deleted. */
export function goesAway(plan: Plan | undefined): PlannedResource[] {
  return changing(plan).filter((r) => runs(r) && r.action === PlanAction.DELETE);
}

/** True for a plan that does nothing but delete. */
export function onlyDeletes(plan: Plan | undefined): boolean {
  const all = changing(plan);
  return all.length > 0 && all.every((r) => r.action === PlanAction.DELETE);
}

/** True for a plan that only makes what wasn't there, as a first deploy does: nothing ran before it. */
export function onlyCreates(plan: Plan | undefined): boolean {
  const s = plan?.summary;
  return s !== undefined && s.create > 0 && s.change === 0 && s.replace === 0 && s.destroy === 0;
}

/** True for a plan with nothing to do: nothing changes, and no server has a step. */
export function isEmpty(plan: Plan | undefined): boolean {
  // A server leaving the fleet is the change, with nothing on it to change as well (ADR 0090).
  return (
    plan !== undefined &&
    plan.removes === undefined &&
    changing(plan).length === 0 &&
    plan.servers.every((s) => s.steps.length === 0)
  );
}

/** True when the server went away during a change's step, so nothing can say whether it ran until the server is back. */
export function wentOffline(change: Change | undefined): boolean {
  return failedStep(change)?.lost === true;
}

/**
 * What a pull found, when every step on every server left what runs exactly as
 * it was: a fact the steps report once they know, so what a plan expected doesn't
 * come into it. One server that replaced it is enough for this to say nothing.
 */
export function foundNothingNewer(change: Change | undefined): string {
  const steps = change?.steps ?? [];
  if (steps.length === 0 || !steps.every((s) => s.did === PlanAction.NONE)) return "";
  return steps[0]?.message ?? "";
}

/**
 * Whether a step replaces what runs only if its pull finds a newer image: it has
 * nothing to change that a container can't change in place. Anything else it
 * changes, such as a container that has stopped or a limit it no longer has, it
 * changes whatever the pull finds. An update's detected digest already tells the
 * plan that there is a different build to pull.
 */
export function replacesIfNewer(step: PlanStep, intent?: Intent): boolean {
  if (!step.pull || step.action !== PlanAction.REPLACE) return false;
  if (intent?.kind === IntentKind.UPGRADE && intent.toDigest && step.resourceId === intent.resourceId) return false;
  return step.changes.every((c) => {
    const path = c.path.replace(/^app\./, "");
    if (path === "restart" || path === "restart_retries") return true;
    return path.startsWith("resources.") && IN_PLACE_LIMITS.has(path) && c.op !== FieldOp.REMOVED;
  });
}

/** The resources a plan replaces only if a pull finds a newer image, on every server it replaces them. */
function ifNewerIn(plan: Plan | undefined): ReadonlySet<string> {
  const steps = (plan?.servers ?? []).flatMap((s) => s.steps);
  const conditional = (step: PlanStep) => replacesIfNewer(step, plan?.intent);
  const certain = new Set(
    steps.filter((s) => s.action === PlanAction.REPLACE && !conditional(s)).map((s) => s.resourceId),
  );
  return new Set(steps.filter((s) => conditional(s) && !certain.has(s.resourceId)).map((s) => s.resourceId));
}

/** Whether all a plan changes depends on its pull finding a newer image, so it may change nothing. */
export function onlyIfNewer(plan: Plan | undefined): boolean {
  const maybe = ifNewerIn(plan).size;
  return maybe > 0 && changing(plan).length === maybe;
}

/** The step of a change that failed, if one did: what the server said is on it. */
export function failedStep(change: Change | undefined): StepProgress | undefined {
  return change?.steps.find((s) => s.state === StepState.FAILED);
}

/** How a step of a plan is going, once its change has started. */
export function progressOf(
  progress: readonly StepProgress[],
  serverId: string,
  resourceId: string,
): StepProgress | undefined {
  return progress.find((p) => p.serverId === serverId && p.resourceId === resourceId);
}

/**
 * A plan's steps in the order they run, in groups: one a wave, for a change that
 * rolls out over several servers (ADR 0094), each its servers in the order they
 * go; one group otherwise.
 */
export interface StepGroup {
  key: string;
  /** The wave, from 1, for a change that rolls out; undefined for one group. */
  wave?: number;
  servers: readonly ServerPlan[];
}

export function stepGroups(plan: Plan | undefined): StepGroup[] {
  let servers = plan?.servers ?? [];
  if (servers.length === 0) return [];
  const waves = plan?.rollout?.waves ?? [];
  const before: StepGroup[] = [];
  if (plan && plan.waveRules >= 2 && servers.some((s) => s.steps.some((step) => step.dockerUpgrade || step.reboot))) {
    // A server can both shed a replica and restart. Show the move
    // separately so it never counts toward the progress of its wave.
    const split = (host: boolean) =>
      servers
        .map((s) => ({ ...s, steps: s.steps.filter((step) => !!(step.dockerUpgrade || step.reboot) === host) }))
        .filter((s) => s.steps.length > 0);
    const moves = split(false);
    if (moves.length) {
      before.push({ key: "drain", servers: moves });
      servers = split(true);
    }
  }
  if (waves.length === 0) return [...before, { key: "all", servers }];
  const byId = new Map(servers.map((s) => [s.serverId, s]));
  const placed = new Set<string>();
  const groups: StepGroup[] = waves.map((w, i) => {
    const members = w.serverIds.map((id) => byId.get(id)).filter((s): s is ServerPlan => s !== undefined);
    for (const s of members) placed.add(s.serverId);
    return { key: `wave-${i + 1}`, wave: i + 1, servers: members };
  });
  // A server in no wave, as one a removal takes out, comes after them all.
  const rest = servers.filter((s) => !placed.has(s.serverId));
  return [
    ...before,
    ...groups.filter((g) => g.servers.length > 0),
    ...(rest.length > 0 ? [{ key: "rest", servers: rest }] : []),
  ];
}

/** How a wave stands as its change applies, from its servers' steps. */
export type WaveState = "waiting" | "running" | "done" | "failed" | "skipped";

/** How a wave stands, and how many of its steps are done, from the change's progress. */
export function waveProgress(
  group: StepGroup,
  progress: readonly StepProgress[],
): { state: WaveState; done: number; total: number } {
  const ids = new Map(group.servers.map((s) => [s.serverId, new Set(s.steps.map((step) => step.resourceId))]));
  const steps = progress.filter(
    (p) => ids.has(p.serverId) && (!p.resourceId || ids.get(p.serverId)?.has(p.resourceId)),
  );
  const total = steps.length || group.servers.reduce((n, s) => n + s.steps.length, 0);
  const done = steps.filter((p) => p.state === StepState.DONE).length;
  // A step that waits once it started, as a reboot's for its server, is running; one that
  // waits before it started, as for the pause before its wave, isn't yet.
  const going = (p: StepProgress) =>
    p.state === StepState.RUNNING || (p.state === StepState.WAITING && p.startTime !== undefined);
  const state: WaveState = steps.some((p) => p.state === StepState.FAILED)
    ? "failed"
    : steps.some(going)
      ? "running"
      : steps.length > 0 && done === steps.length
        ? "done"
        : steps.length > 0 &&
            steps.every((p) => p.state === StepState.SKIPPED || p.state === StepState.DONE) &&
            done < steps.length
          ? "skipped"
          : "waiting";
  return { state, done, total };
}

/** True once a plan has more than one server, which is when which one starts to matter (PRD principle 4). */
export function isFleet(plan: Plan | undefined): boolean {
  return (plan?.servers ?? []).length > 1;
}

/**
 * A server's refusal to plan, as the control plane says it: "can't plan on web-2: can't plan
 * server.host host in srv_…: why". The server's name, the kind of what it couldn't plan where the
 * message names one, and why, with no ID in it. Undefined for any other message.
 */
export function planRefusal(message: string): { server: string; kind: string; reason: string } | undefined {
  const found = /^can't plan on ([^:]+): (?:can't plan ([a-z][\w.]*) \S+ in srv_[0-9A-Za-z]+: )?(.+)$/is.exec(
    message.trim(),
  );
  if (!found) return undefined;
  const [, server = "", kind = "", reason = ""] = found;
  return { server, kind, reason: reason.replace(/ in srv_[0-9A-Za-z]+/g, "") };
}

/**
 * A message from the API without the IDs that say nothing to whoever reads it,
 * as an older agent's may have: "service web in env_01M…" reads "web".
 */
export function withoutIds(message: string): string {
  // A firewall change its server refused at planning says why after the
  // machine's own words for where: only the why is for a person.
  const refused = planRefusal(message);
  if (refused && /^firewall\.(?:rule|policy)$/.test(refused.kind)) {
    return refused.reason.charAt(0).toUpperCase() + refused.reason.slice(1);
  }
  return message
    .replace(/^.*?\bisn't valid: /, "")
    .replace(/\bservice (\S+) in env_[0-9A-Za-z]+/g, "$1")
    .replace(/ in env_[0-9A-Za-z]+/g, "")
    .replace(/ \((?:in )?chg_[0-9A-Za-z]+\)/g, "");
}

/**
 * Splits a message from the server into its fact, to lead with, and what
 * follows: "x can't be pulled. Check the name." The full stop of a machine
 * value, as in nginx:1.27, has no space after it, so it never ends a sentence.
 */
/** A server's words as people read them: a quote inside what it quoted, such as a Dockerfile's step, without the backslash Go quotes it with. */
export function shownQuotes(text: string): string {
  return text.replace(/\\(["\\])/g, "$1");
}

export function factAndRest(message: string): [string, string] {
  // Go's errors start lowercase. A name a message starts with keeps its case, so only the common words change.
  const text = message.trim().replace(/^(the|a|an|another|this|there|can't)\b/, (word) => {
    return word.charAt(0).toUpperCase() + word.slice(1);
  });
  // What a health check's command printed comes in quotes, and its full stops aren't the server's.
  let quoted = false;
  for (const mark of text.matchAll(/\\.|"|[.!?](\s+|$)|。/g)) {
    if (mark[0] === '"') quoted = !quoted;
    if (quoted || mark[0] === '"' || mark[0].startsWith("\\")) continue;
    return [text.slice(0, mark.index), text.slice(mark.index + mark[0].length).trim()];
  }
  return [text, ""];
}
