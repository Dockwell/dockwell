// SPDX-License-Identifier: AGPL-3.0-only

import type { I18n, MessageDescriptor } from "@lingui/core";
import { msg } from "@lingui/core/macro";

import { formatDateTime } from "../../lib/format";

/*
 * A change's title in the reader's language (#1049, H1, and its review's M1). The control plane, the CLI and the
 * panel each title a change in English when they plan it, from a fixed template; this words each template again
 * for whoever reads it. A title no template matches is someone's own words, and stays as they wrote them.
 *
 * A title someone typed is never reordered around words of another language (the re-check's N4): a template's name
 * slots must name what the panel knows, a server, an app or database, a project, a website or a domain, from the
 * lists it already has, and free text goes only beside such a name. summaries.test.ts reads every template in the
 * sources, and fails on one this doesn't word.
 */

/** The names the panel knows, from the lists it has read: servers, apps and databases, projects, websites, domains. */
export interface KnownNames {
  has(name: string): boolean;
}

/** Nothing known yet: only titles whose every slot is a plain value are worded. */
export const NO_NAMES: KnownNames = { has: () => false };

type Say = (m: RegExpExecArray, i18n: I18n) => string;

/**
 * Each slot's kind, a letter a group: k a known name, l known names as a list or a count of servers, d a known
 * domain, w one plain word or value, t free text, which a template has only beside a k, l or d.
 */
type Slots = string;

/** Whether each matched value is what its slot takes. */
function fits(m: RegExpExecArray, slots: Slots, known: KnownNames): boolean {
  return [...slots].every((slot, i) => {
    const value = m[i + 1] ?? "";
    switch (slot) {
      case "k":
      case "d":
        return known.has(value);
      case "l":
        return /^\d+ (servers?|apps?)$/.test(value) || value.split(/, | and /).every((name) => known.has(name));
    }
    return true;
  });
}

const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/**
 * A time an older title wrote in UTC, "6 Dec 2026, 07:22", in the reader's own time zone, as every other
 * time on the page is; anything else as it was written.
 */
export function inReadersZone(written: string, locale: string): string {
  const m = /^(\d{1,2}) ([A-Z][a-z]{2}) (\d{4}), (\d{2}):(\d{2})$/.exec(written);
  const month = m ? MONTHS.indexOf(m[2] ?? "") : -1;
  if (!m || month < 0) return written;
  const [day, year, hour, minute] = [m[1], m[3], m[4], m[5]].map(Number) as [number, number, number, number];
  const at = new Date(Date.UTC(year, month, day, hour, minute));
  // Only a real moment: Date.UTC would roll "31 Feb" or "99:99" over into another (the review's L4).
  const real =
    hour <= 23 && minute <= 59 && at.getUTCFullYear() === year && at.getUTCMonth() === month && at.getUTCDate() === day;
  return real ? formatDateTime(at, locale) : written;
}

/** Most specific first: the first that matches and fits words it. */
const TEMPLATES: readonly [RegExp, Slots, Say][] = [
  [/^Resume GitLab webhooks$/, "", (_m, i18n) => i18n._(msg`Resume GitLab webhooks`)],
  // Previews of a branch (ADR 0139), before the broad Disable, Close and Update templates.
  [
    /^Configure preview rules on (\S+) \((\S+)\)$/,
    "kd",
    ([, env = "", zone = ""], i18n) => i18n._(msg`Configure preview rules on ${env} (${zone})`),
  ],
  [/^Disable previews on (\S+)$/, "k", ([, env = ""], i18n) => i18n._(msg`Disable previews on ${env}`)],
  [
    /^Open preview (\S+) for (\S+) at (\S+)$/,
    "kww",
    ([, preview = "", branch = "", commit = ""], i18n) =>
      i18n._(msg`Open preview ${preview} for ${branch} at ${commit}`),
  ],
  [
    /^Redeploy preview (\S+) for (\S+) at (\S+)$/,
    "kww",
    ([, preview = "", branch = "", commit = ""], i18n) =>
      i18n._(msg`Redeploy preview ${preview} for ${branch} at ${commit}`),
  ],
  [/^Expire preview (\S+)$/, "k", ([, preview = ""], i18n) => i18n._(msg`Expire preview ${preview}`)],
  [/^Close preview (\S+)$/, "k", ([, preview = ""], i18n) => i18n._(msg`Close preview ${preview}`)],
  [
    /^Remove shared values from preview (\S+) after (\S+) became protected$/,
    "kk",
    ([, preview = "", source = ""], i18n) =>
      i18n._(msg`Remove shared values from preview ${preview} after ${source} became protected`),
  ],
  [
    /^Share (\S+) (\S+) with previews on (\S+)$/,
    "wkk",
    ([, kind = "", name = "", environment = ""], i18n) =>
      i18n._(msg`Share ${kind} ${name} with previews on ${environment}`),
  ],
  [
    /^Stop sharing (\S+) (\S+) with previews on (\S+)$/,
    "wkk",
    ([, kind = "", name = "", environment = ""], i18n) =>
      i18n._(msg`Stop sharing ${kind} ${name} with previews on ${environment}`),
  ],
  [
    /^Save the client secret for GitHub App (\S+)$/,
    "k",
    ([, app = ""], i18n) => i18n._(msg`Save the client secret for GitHub App ${app}`),
  ],
  [
    /^Share the connection (.+) with previews$/,
    "k",
    ([, label = ""], i18n) => i18n._(msg`Share the connection ${label} with previews`),
  ],
  [
    /^Stop sharing the connection (.+) with previews$/,
    "k",
    ([, label = ""], i18n) => i18n._(msg`Stop sharing the connection ${label} with previews`),
  ],
  [
    /^Add wildcard certificate for \*\.(\S+)$/,
    "d",
    ([, zone = ""], i18n) => i18n._(msg`Add wildcard certificate for *.${zone}`),
  ],
  // A network moved out of a server's fleet range, or removed there (#1060).
  [
    /^Move network (\S+) out of the fleet range on (\S+)$/,
    "wk",
    ([, network = "", server = ""], i18n) => i18n._(msg`Move network ${network} out of the fleet range on ${server}`),
  ],
  [
    /^Remove network (\S+) on (\S+)$/,
    "wk",
    ([, network = "", server = ""], i18n) => i18n._(msg`Remove network ${network} on ${server}`),
  ],
  [
    /^Disconnect (\S+) from (.+?), keeping its values but its keys: (.+?) go, and the app runs without them$/,
    "ktt",
    ([, app = "", connection = "", keys = ""], i18n) =>
      i18n._(
        msg`Disconnect ${app} from ${connection}, keeping its values but its keys: ${keys} go, and the app runs without them`,
      ),
  ],
  [
    /^Move what's installed from the catalog built into Dockwell to the catalog ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) =>
      i18n._(msg`Move what's installed from the catalog built into Dockwell to the catalog ${name}`),
  ],
  [
    /^Update (\S+) to its catalog's newer release on its own, in its window$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Update ${name} to its catalog's newer release on its own, in its window`),
  ],
  [
    /^Restore the catalog source for (\S+)$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Restore the catalog source for ${name}`),
  ],
  [
    /^Update (\S+) to the newest build of (\S+) on its own, in its window$/,
    "kw",
    ([, name = "", image = ""], i18n) =>
      i18n._(msg`Update ${name} to the newest build of ${image} on its own, in its window`),
  ],
  [
    /^Update (\S+) to (\S+) on its own, in its window$/,
    "kw",
    ([, name = "", image = ""], i18n) => i18n._(msg`Update ${name} to ${image} on its own, in its window`),
  ],
  [
    /^Show the values installed apps set that aren't secrets$/,
    "",
    (_, i18n) => i18n._(msg`Show the values installed apps set that aren't secrets`),
  ],
  [
    /^Build settings name (\S+) by its ID, for its rename to (\S+)$/,
    "kk",
    ([, was = "", now = ""], i18n) => i18n._(msg`Build settings name ${was} by its ID, for its rename to ${now}`),
  ],
  [
    /^Accept changed SSH host key for deploy key ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Accept changed SSH host key for deploy key ${name}`),
  ],
  [
    /^Set up the default project and environment$/,
    "",
    (_, i18n) => i18n._(msg`Set up the default project and environment`),
  ],
  [
    /^Keep the changes made to (\S+) outside Dockwell$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Keep the changes made to ${name} outside Dockwell`),
  ],
  [
    /^Stop waiting for removed servers to serve (.+?)$/,
    "l",
    ([, domains = ""], i18n) => i18n._(msg`Stop waiting for removed servers to serve ${domains}`),
  ],
  [
    /^Stop backing up (\S+)'s database on a schedule$/,
    "k",
    ([, need = ""], i18n) => i18n._(msg`Stop backing up ${need}'s database on a schedule`),
  ],
  [
    /^Add Dockwell's own catalog, following (\S+)$/,
    "w",
    ([, branch = ""], i18n) => i18n._(msg`Add Dockwell's own catalog, following ${branch}`),
  ],
  // Live fleet domain and zone batch DNS provider moves (ADR 0138).
  [
    /^Release DNS management for (\S+) \((\d+) domains?\)$/,
    "dw",
    ([, zone = "", count = ""], i18n) =>
      count === "1"
        ? i18n._(msg`Release DNS management for ${zone} (1 domain)`)
        : i18n._(msg`Release DNS management for ${zone} (${count} domains)`),
  ],
  [
    /^Release DNS management for (\S+)$/,
    "d",
    ([, domain = ""], i18n) => i18n._(msg`Release DNS management for ${domain}`),
  ],
  [
    /^Renew HTTPS for (\S+) through (.+?)$/,
    "dt",
    ([, domain = "", provider = ""], i18n) => i18n._(msg`Renew HTTPS for ${domain} through ${provider}`),
  ],
  [
    /^Turn off DNSSEC before moving (\S+) DNS$/,
    "d",
    ([, domain = ""], i18n) => i18n._(msg`Turn off DNSSEC before moving ${domain} DNS`),
  ],
  [
    /^Finish moving (\S+) \((\d+) domains?\) DNS to (.+?) and release old records$/,
    "dwt",
    ([, zone = "", count = "", toProvider = ""], i18n) =>
      count === "1"
        ? i18n._(msg`Finish moving ${zone} (1 domain) DNS to ${toProvider} and release old records`)
        : i18n._(msg`Finish moving ${zone} (${count} domains) DNS to ${toProvider} and release old records`),
  ],
  [
    /^Finish moving (\S+) DNS to (.+?) and release old records$/,
    "dt",
    ([, domain = "", toProvider = ""], i18n) =>
      i18n._(msg`Finish moving ${domain} DNS to ${toProvider} and release old records`),
  ],
  [
    /^Cancel moving (\S+) \((\d+) domains?\) DNS to (.+?) and release new records$/,
    "dwt",
    ([, zone = "", count = "", toProvider = ""], i18n) =>
      count === "1"
        ? i18n._(msg`Cancel moving ${zone} (1 domain) DNS to ${toProvider} and release new records`)
        : i18n._(msg`Cancel moving ${zone} (${count} domains) DNS to ${toProvider} and release new records`),
  ],
  [
    /^Cancel moving (\S+) DNS to (.+?) and release new records$/,
    "dt",
    ([, domain = "", toProvider = ""], i18n) =>
      i18n._(msg`Cancel moving ${domain} DNS to ${toProvider} and release new records`),
  ],
  [
    /^Start moving (\S+) \((\d+) domains?\) DNS from (.+?) to (.+?)$/,
    "dwtt",
    ([, zone = "", count = "", fromProvider = "", toProvider = ""], i18n) =>
      count === "1"
        ? i18n._(msg`Start moving ${zone} (1 domain) DNS from ${fromProvider} to ${toProvider}`)
        : i18n._(msg`Start moving ${zone} (${count} domains) DNS from ${fromProvider} to ${toProvider}`),
  ],
  [
    /^Start moving (\S+) DNS from (.+?) to (.+?)$/,
    "dtt",
    ([, domain = "", fromProvider = "", toProvider = ""], i18n) =>
      i18n._(msg`Start moving ${domain} DNS from ${fromProvider} to ${toProvider}`),
  ],
  [
    /^Add (\d+) domains? to (\S+) DNS move to (.+?)$/,
    "wdt",
    ([, count = "", zone = "", toProvider = ""], i18n) =>
      count === "1"
        ? i18n._(msg`Add 1 domain to ${zone} DNS move to ${toProvider}`)
        : i18n._(msg`Add ${count} domains to ${zone} DNS move to ${toProvider}`),
  ],
  [
    /^Cancel moving (\S+) \((\d+) domains?\) DNS to (.+?)$/,
    "dwt",
    ([, zone = "", count = "", toProvider = ""], i18n) =>
      count === "1"
        ? i18n._(msg`Cancel moving ${zone} (1 domain) DNS to ${toProvider}`)
        : i18n._(msg`Cancel moving ${zone} (${count} domains) DNS to ${toProvider}`),
  ],
  [
    /^Cancel moving (\S+) DNS to (.+?)$/,
    "dt",
    ([, domain = "", toProvider = ""], i18n) => i18n._(msg`Cancel moving ${domain} DNS to ${toProvider}`),
  ],
  [
    /^Finish moving (\S+) \((\d+) domains?\) DNS to (.+?)$/,
    "dwt",
    ([, zone = "", count = "", toProvider = ""], i18n) =>
      count === "1"
        ? i18n._(msg`Finish moving ${zone} (1 domain) DNS to ${toProvider}`)
        : i18n._(msg`Finish moving ${zone} (${count} domains) DNS to ${toProvider}`),
  ],
  [
    /^Finish moving (\S+) DNS to (.+?)$/,
    "dt",
    ([, domain = "", toProvider = ""], i18n) => i18n._(msg`Finish moving ${domain} DNS to ${toProvider}`),
  ],
  [
    /^Put the record for (\S+) back at (\S+)$/,
    "dw",
    ([, name = "", displayName = ""], i18n) => i18n._(msg`Put the record for ${name} back at ${displayName}`),
  ],
  [/^Select measured private network paths$/, "", (_, i18n) => i18n._(msg`Select measured private network paths`)],
  [
    /^Disconnect (\S+) from (.+?), keeping its values$/,
    "kt",
    ([, app = "", connection = ""], i18n) => i18n._(msg`Disconnect ${app} from ${connection}, keeping its values`),
  ],
  [
    /^Add the user ([A-Za-z0-9][\w.-]*) to (\S+), with the database ([A-Za-z0-9][\w.-]*)$/,
    "wkw",
    ([, user = "", name = "", db = ""], i18n) => i18n._(msg`Add the user ${user} to ${name}, with the database ${db}`),
  ],
  [
    /^Delete database ([A-Za-z0-9][\w.-]*) from (\S+) \(keeps user ([A-Za-z0-9][\w.-]*)\)$/,
    "wkw",
    ([, db = "", name = "", user = ""], i18n) => i18n._(msg`Delete database ${db} from ${name} (keeps user ${user})`),
  ],
  [
    /^Delete database ([A-Za-z0-9][\w.-]*) and its user ([A-Za-z0-9][\w.-]*) from (\S+)$/,
    "wwk",
    ([, db = "", user = "", name = ""], i18n) => i18n._(msg`Delete database ${db} and its user ${user} from ${name}`),
  ],
  [
    /^Change the domains that redirect to (\S+)$/,
    "d",
    ([, domain = ""], i18n) => i18n._(msg`Change the domains that redirect to ${domain}`),
  ],
  [
    /^Create database ([A-Za-z0-9][\w.-]*) on (\S+) with new user ([A-Za-z0-9][\w.-]*)$/,
    "wkw",
    ([, db = "", name = "", user = ""], i18n) => i18n._(msg`Create database ${db} on ${name} with new user ${user}`),
  ],
  [
    /^Upgrade (\S+) to release (\d+) of (.+?), the same ([\w.+-]+)$/,
    "kwtw",
    ([, project = "", release = "", app = "", version = ""], i18n) =>
      i18n._(msg`Upgrade ${project} to release ${release} of ${app}, the same ${version}`),
  ],
  [
    /^Restore (\S+) as ([A-Za-z0-9][\w.-]*)$/,
    "kw",
    ([, name = "", into = ""], i18n) => i18n._(msg`Restore ${name} as ${into}`),
  ],
  // As titled before the backup's time was left to the plan: a time in UTC, said again in the reader's zone.
  [
    /^Restore (\S+) as ([A-Za-z0-9][\w.-]*), from its backup of (.+?)$/,
    "kwt",
    ([, name = "", into = "", written = ""], i18n) => {
      // Bound first, so translators see {when}, not a placeholder by number (the review's L2).
      const when = inReadersZone(written, i18n.locale);
      return i18n._(msg`Restore ${name} as ${into}, from its backup of ${when}`);
    },
  ],
  [
    /^Replace lost replicas for (\S+) after (.+?)$/,
    "kt",
    ([, name = "", after = ""], i18n) => i18n._(msg`Replace lost replicas for ${name} after ${after}`),
  ],
  [
    /^Keep replicas where they are for (\S+)$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Keep replicas where they are for ${name}`),
  ],
  [
    /^Pin SSH host key for deploy key ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Pin SSH host key for deploy key ${name}`),
  ],
  [/^Review the fleet private network$/, "", (_, i18n) => i18n._(msg`Review the fleet private network`)],
  [
    /^Update (\S+) to the newest build of (\S+)$/,
    "kw",
    ([, name = "", image = ""], i18n) => i18n._(msg`Update ${name} to the newest build of ${image}`),
  ],
  [/^Set up the default alert rules$/, "", (_, i18n) => i18n._(msg`Set up the default alert rules`)],
  [
    /^Use automatic certificate for (\S+)$/,
    "d",
    ([, domain = ""], i18n) => i18n._(msg`Use automatic certificate for ${domain}`),
  ],
  [
    /^Upload custom certificate for (\S+)$/,
    "d",
    ([, domain = ""], i18n) => i18n._(msg`Upload custom certificate for ${domain}`),
  ],
  [
    /^Delete Compose workloads from (\S+)$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Delete Compose workloads from ${name}`),
  ],
  [
    /^Create database ([A-Za-z0-9][\w.-]*) on (\S+) owned by ([A-Za-z0-9][\w.-]*)$/,
    "wkw",
    ([, db = "", name = "", user = ""], i18n) => i18n._(msg`Create database ${db} on ${name} owned by ${user}`),
  ],
  [
    /^Change the build registry for (\S+)$/,
    "k",
    ([, label = ""], i18n) => i18n._(msg`Change the build registry for ${label}`),
  ],
  [
    /^Stop backing up ([A-Za-z0-9][\w.-]*) on a schedule$/,
    "w",
    ([, volume = ""], i18n) => i18n._(msg`Stop backing up ${volume} on a schedule`),
  ],
  [
    /^Remove the GitLab connection ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Remove the GitLab connection ${name}`),
  ],
  [/^Remove unused Docker networks$/, "", (_, i18n) => i18n._(msg`Remove unused Docker networks`)],
  [
    /^Change automatic updates on (.+?)$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Change automatic updates on ${name}`),
  ],
  [
    /^Put back the update time on (.+?)$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Put back the update time on ${name}`),
  ],
  [
    /^Stop managing update times on (.+?)$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Stop managing update times on ${name}`),
  ],
  [/^Install security updates on (.+?)$/, "l", ([, on = ""], i18n) => i18n._(msg`Install security updates on ${on}`)],
  [
    /^Connect (\S+) to (\S+), taking on ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*)$/,
    "kkww",
    ([, app = "", database = "", user = "", db = ""], i18n) =>
      i18n._(msg`Connect ${app} to ${database}, taking on ${user} on ${db}`),
  ],
  [
    /^Change the build server for (\S+)$/,
    "k",
    ([, label = ""], i18n) => i18n._(msg`Change the build server for ${label}`),
  ],
  [
    /^Remove (\d+) firewall rules from (\S+)$/,
    "wk",
    ([, count = "", name = ""], i18n) => i18n._(msg`Remove ${count} firewall rules from ${name}`),
  ],
  [
    /^Remove the sign-in provider ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Remove the sign-in provider ${name}`),
  ],
  [/^Remove unused Docker volumes$/, "", (_, i18n) => i18n._(msg`Remove unused Docker volumes`)],
  [/^Update (\S+) from a Compose file$/, "k", ([, name = ""], i18n) => i18n._(msg`Update ${name} from a Compose file`)],
  [/^Import Docker image archive$/, "", (_, i18n) => i18n._(msg`Import Docker image archive`)],
  [
    /^Move the catalog ([A-Za-z0-9][\w.-]*) from (\S+) to (\S+)$/,
    "www",
    ([, name = "", from = "", to = ""], i18n) => i18n._(msg`Move the catalog ${name} from ${from} to ${to}`),
  ],
  [
    /^Change the password of ([A-Za-z0-9][\w.-]*) in (\S+)$/,
    "wk",
    ([, user = "", name = ""], i18n) => i18n._(msg`Change the password of ${user} in ${name}`),
  ],
  [
    /^Make ([A-Za-z0-9][\w.-]*) on (\S+) a shared variable$/,
    "wk",
    ([, name = "", app = ""], i18n) => i18n._(msg`Make ${name} on ${app} a shared variable`),
  ],
  [/^Remove unused Docker images$/, "", (_, i18n) => i18n._(msg`Remove unused Docker images`)],
  [
    /^Upgrade Docker on (.+?) to the selected releases$/,
    "l",
    ([, servers = ""], i18n) => i18n._(msg`Upgrade Docker on ${servers} to the selected releases`),
  ],
  [
    /^Upgrade Docker on (.+?) to (\S+)$/,
    "lw",
    ([, servers = "", version = ""], i18n) => i18n._(msg`Upgrade Docker on ${servers} to ${version}`),
  ],
  [
    /^Upgrade the agents on (.+?) to (\S+)$/,
    "lw",
    ([, on = "", version = ""], i18n) => i18n._(msg`Upgrade the agents on ${on} to ${version}`),
  ],
  [
    /^Keep (\S+)'s new owner password$/,
    "k",
    ([, project = ""], i18n) => i18n._(msg`Keep ${project}'s new owner password`),
  ],
  [
    /^Import (\d+) firewall rules on (\S+)$/,
    "wk",
    ([, count = "", name = ""], i18n) => i18n._(msg`Import ${count} firewall rules on ${name}`),
  ],
  [/^Take over ufw on (.+?)$/, "k", ([, name = ""], i18n) => i18n._(msg`Take over ufw on ${name}`)],
  [
    /^Remove the registry login ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Remove the registry login ${name}`),
  ],
  [
    /^Stop writing the ([A-Za-z0-9][\w.-]*) jail on (\S+)$/,
    "wk",
    ([, jail = "", name = ""], i18n) => i18n._(msg`Stop writing the ${jail} jail on ${name}`),
  ],
  [/^Use the pool's policy for (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Use the pool's policy for ${name}`)],
  [
    /^Stop ([A-Za-z0-9][\w.-]*) starting at boot on (.+?)$/,
    "wl",
    ([, unit = "", on = ""], i18n) => i18n._(msg`Stop ${unit} starting at boot on ${on}`),
  ],
  [
    /^Upgrade the agent on (.+?) to (\S+)$/,
    "lw",
    ([, on = "", version = ""], i18n) => i18n._(msg`Upgrade the agent on ${on} to ${version}`),
  ],
  [
    /^Settle (\S+): its owner exists$/,
    "k",
    ([, project = ""], i18n) => i18n._(msg`Settle ${project}: its owner exists`),
  ],
  [
    /^Have the catalog ([A-Za-z0-9][\w.-]*) follow (\S+)$/,
    "ww",
    ([, name = "", branch = ""], i18n) => i18n._(msg`Have the catalog ${name} follow ${branch}`),
  ],
  [/^Back up (\S+)'s database daily$/, "k", ([, need = ""], i18n) => i18n._(msg`Back up ${need}'s database daily`)],
  [
    /^Remove the alert channel ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Remove the alert channel ${name}`),
  ],
  [
    /^Remove the database user ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, who = ""], i18n) => i18n._(msg`Remove the database user ${who}`),
  ],
  [/^Clean up Docker artifacts$/, "", (_, i18n) => i18n._(msg`Clean up Docker artifacts`)],
  [/^Remove Docker build cache$/, "", (_, i18n) => i18n._(msg`Remove Docker build cache`)],
  [/^Replace lost replica of (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Replace lost replica of ${name}`)],
  // Recovery's additive half, which the fleet guard lets go first (ADR 0147).
  [
    /^Add a replica of (\S+) beside its lost one$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Add a replica of ${name} beside its lost one`),
  ],
  // The reconciler's own steps (ADR 0147).
  [
    /^Add a replica of (\S+) to drain (.+)$/,
    "k",
    ([, name = "", server = ""], i18n) => i18n._(msg`Add a replica of ${name} to drain ${server}`),
  ],
  [
    /^Take the extra replica of (\S+) off (.+)$/,
    "k",
    ([, name = "", server = ""], i18n) => i18n._(msg`Take the extra replica of ${name} off ${server}`),
  ],
  // A drain's second step, once its replacement is shown serving (ADR 0147).
  [
    /^Finish draining (.+?): take (\S+) off it$/,
    "k",
    ([, server = "", name = ""], i18n) => i18n._(msg`Finish draining ${server}: take ${name} off it`),
  ],
  [/^Disconnect Hetzner Cloud$/, "", (_, i18n) => i18n._(msg`Disconnect Hetzner Cloud`)],
  [
    /^Send (\S+) the certificate for (\S+)$/,
    "kd",
    ([, server = "", domain = ""], i18n) => i18n._(msg`Send ${server} the certificate for ${domain}`),
  ],
  [
    /^Stop serving (\S+) on servers that left DNS$/,
    "d",
    ([, domain = ""], i18n) => i18n._(msg`Stop serving ${domain} on servers that left DNS`),
  ],
  [
    /^Stop serving (\S+) on (\S+)$/,
    "dk",
    ([, domain = "", server = ""], i18n) => i18n._(msg`Stop serving ${domain} on ${server}`),
  ],
  [/^Serve (\S+) from every server$/, "d", ([, domain = ""], i18n) => i18n._(msg`Serve ${domain} from every server`)],
  [/^Run (\S+) from a Compose file$/, "k", ([, name = ""], i18n) => i18n._(msg`Run ${name} from a Compose file`)],
  [
    /^Promote the (PostgreSQL|MySQL|MariaDB|Redis|Valkey|MongoDB|ClickHouse) replica on (\S+)$/,
    "wk",
    ([, engine = "", server = ""], i18n) => i18n._(msg`Promote the ${engine} replica on ${server}`),
  ],
  [/^Forget (\S+)'s owner password$/, "k", ([, app = ""], i18n) => i18n._(msg`Forget ${app}'s owner password`)],
  [/^Prove names by DNS through RFC 2136$/, "", (_, i18n) => i18n._(msg`Prove names by DNS through RFC 2136`)],
  [/^Prove names by DNS through Hetzner$/, "", (_, i18n) => i18n._(msg`Prove names by DNS through Hetzner`)],
  [/^Prove names by DNS through Cloudflare$/, "", (_, i18n) => i18n._(msg`Prove names by DNS through Cloudflare`)],
  [
    /^Change the DNS provider ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Change the DNS provider ${name}`),
  ],
  [
    /^Put the record for (\S+) back at Hetzner$/,
    "d",
    ([, name = ""], i18n) => i18n._(msg`Put the record for ${name} back at Hetzner`),
  ],
  [
    /^Put the record for (\S+) back at Cloudflare$/,
    "d",
    ([, name = ""], i18n) => i18n._(msg`Put the record for ${name} back at Cloudflare`),
  ],
  [
    /^Remove the DNS provider ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Remove the DNS provider ${name}`),
  ],
  [
    /^Stop sending backups to ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Stop sending backups to ${name}`),
  ],
  [
    /^Switch (\d+) websites to PHP ([\w.+-]+)$/,
    "ww",
    ([, count = "", php = ""], i18n) => i18n._(msg`Switch ${count} websites to PHP ${php}`),
  ],
  [/^Update SSH settings on (\S+)$/, "k", ([, server = ""], i18n) => i18n._(msg`Update SSH settings on ${server}`)],
  [
    /^Deploy (\S+) to (\S+), pushed to (\S+)$/,
    "wkw",
    ([, commit = "", name = "", ref = ""], i18n) => i18n._(msg`Deploy ${commit} to ${name}, pushed to ${ref}`),
  ],
  [/^Set Docker log rotation$/, "", (_, i18n) => i18n._(msg`Set Docker log rotation`)],
  [
    /^Remove the (PostgreSQL|MySQL|MariaDB|Redis|Valkey|MongoDB|ClickHouse) replica on (\S+)$/,
    "wk",
    ([, engine = "", server = ""], i18n) => i18n._(msg`Remove the ${engine} replica on ${server}`),
  ],
  [/^Change the password of (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Change the password of ${name}`)],
  [
    /^Add backup destination ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Add backup destination ${name}`),
  ],
  [
    /^Put (\S+) back at (\S+)$/,
    "dw",
    ([, name = "", providerName = ""], i18n) => i18n._(msg`Put ${name} back at ${providerName}`),
  ],
  [/^Add each server's host$/, "", (_, i18n) => i18n._(msg`Add each server's host`)],
  [/^Serve (\S+) from one server$/, "d", ([, domain = ""], i18n) => i18n._(msg`Serve ${domain} from one server`)],
  [
    /^Add the catalog ([A-Za-z0-9][\w.-]*) from (\S+)$/,
    "ww",
    ([, name = "", repository = ""], i18n) => i18n._(msg`Add the catalog ${name} from ${repository}`),
  ],
  [
    /^Delete database ([A-Za-z0-9][\w.-]*) from (\S+)$/,
    "wk",
    ([, db = "", name = ""], i18n) => i18n._(msg`Delete database ${db} from ${name}`),
  ],
  [
    /^Change log (?:forwarding for|drain) ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Change log drain ${name}`),
  ],
  [
    /^Change the connection ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Change the connection ${name}`),
  ],
  [
    /^Remove the connection ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Remove the connection ${name}`),
  ],
  [
    /^Update kept-open ports for ([A-Za-z0-9][\w.-]*) on (\S+)$/,
    "wk",
    ([, ruleName = "", name = ""], i18n) => i18n._(msg`Update kept-open ports for ${ruleName} on ${name}`),
  ],
  [
    /^Update ([A-Za-z0-9][\w.-]*) and allow (\d+)\/(tcp|udp) on (\S+)$/,
    "wwwk",
    ([, withRule = "", n = "", portProtocol = "", serverName = ""], i18n) =>
      i18n._(msg`Update ${withRule} and allow ${n}/${portProtocol} on ${serverName}`),
  ],
  [
    /^Update ([A-Za-z0-9][\w.-]*) and allow addresses on (\S+)$/,
    "wk",
    ([, withRule = "", serverName = ""], i18n) => i18n._(msg`Update ${withRule} and allow addresses on ${serverName}`),
  ],
  [
    /^Remove the rule ([A-Za-z0-9][\w.-]*) from (\S+)$/,
    "wk",
    ([, rule = "", name = ""], i18n) => i18n._(msg`Remove the rule ${rule} from ${name}`),
  ],
  [
    /^Edit the rule ([A-Za-z0-9][\w.-]*) on (\S+)$/,
    "wk",
    ([, name = "", serverName = ""], i18n) => i18n._(msg`Edit the rule ${name} on ${serverName}`),
  ],
  [
    /^Deny (\d+)\/(tcp|udp) on (\S+)$/,
    "wwk",
    ([, n = "", portProtocol = "", serverName = ""], i18n) => i18n._(msg`Deny ${n}/${portProtocol} on ${serverName}`),
  ],
  [
    /^Allow (\d+)\/(tcp|udp) on (\S+)$/,
    "wwk",
    ([, n = "", portProtocol = "", serverName = ""], i18n) => i18n._(msg`Allow ${n}/${portProtocol} on ${serverName}`),
  ],
  [/^Deny addresses on (\S+)$/, "k", ([, serverName = ""], i18n) => i18n._(msg`Deny addresses on ${serverName}`)],
  [/^Allow addresses on (\S+)$/, "k", ([, serverName = ""], i18n) => i18n._(msg`Allow addresses on ${serverName}`)],
  [/^Deny everything else on (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Deny everything else on ${name}`)],
  [
    /^Let in what no rule drops on (\S+)$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Let in what no rule drops on ${name}`),
  ],
  [/^Run (\S+) as a Dockwell app$/, "k", ([, app = ""], i18n) => i18n._(msg`Run ${app} as a Dockwell app`)],
  [
    /^Use ([A-Za-z0-9][\w.-]*) for every project$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Use ${name} for every project`),
  ],
  [/^Connect Hetzner Cloud$/, "", (_, i18n) => i18n._(msg`Connect Hetzner Cloud`)],
  [/^Connect DigitalOcean$/, "", (_, i18n) => i18n._(msg`Connect DigitalOcean`)],
  [/^Connect Vultr$/, "", (_, i18n) => i18n._(msg`Connect Vultr`)],
  [
    /^Retire what Dockwell can't check at DigitalOcean$/,
    "",
    (_, i18n) => i18n._(msg`Retire what Dockwell can't check at DigitalOcean`),
  ],
  [
    /^Retire what Dockwell can't check at Vultr$/,
    "",
    (_, i18n) => i18n._(msg`Retire what Dockwell can't check at Vultr`),
  ],
  [/^Disconnect Vultr$/, "", (_, i18n) => i18n._(msg`Disconnect Vultr`)],
  [/^Replace the Vultr API key$/, "", (_, i18n) => i18n._(msg`Replace the Vultr API key`)],
  [/^Create (\S+) on Vultr$/, "k", ([, name = ""], i18n) => i18n._(msg`Create ${name} on Vultr`)],
  [/^Delete (\S+) at Vultr$/, "k", ([, name = ""], i18n) => i18n._(msg`Delete ${name} at Vultr`)],
  [/^Resolve (\S+)'s create at Vultr$/, "k", ([, name = ""], i18n) => i18n._(msg`Resolve ${name}'s create at Vultr`)],
  [/^Disconnect DigitalOcean$/, "", (_, i18n) => i18n._(msg`Disconnect DigitalOcean`)],
  [/^Replace the DigitalOcean token$/, "", (_, i18n) => i18n._(msg`Replace the DigitalOcean token`)],
  [/^Create (\S+) on DigitalOcean$/, "k", ([, name = ""], i18n) => i18n._(msg`Create ${name} on DigitalOcean`)],
  [/^Delete (\S+) at DigitalOcean$/, "k", ([, name = ""], i18n) => i18n._(msg`Delete ${name} at DigitalOcean`)],
  [
    /^Resolve (\S+)'s create at DigitalOcean$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Resolve ${name}'s create at DigitalOcean`),
  ],
  [
    /^Connect (\S+) to (\S+), as ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*)$/,
    "kkww",
    ([, app = "", database = "", user = "", db = ""], i18n) =>
      i18n._(msg`Connect ${app} to ${database}, as ${user} on ${db}`),
  ],
  [
    /^Use Compose template ([A-Za-z0-9][\w.-]*)$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Use Compose template ${name}`),
  ],
  [
    /^Send (\S+)'s mail through (.+?)$/,
    "kt",
    ([, project = "", connection = ""], i18n) => i18n._(msg`Send ${project}'s mail through ${connection}`),
  ],
  [
    /^Move the website (\S+) to (\S+)$/,
    "dw",
    ([, main = "", typed = ""], i18n) => i18n._(msg`Move the website ${main} to ${typed}`),
  ],
  [/^Set (\S+) to Full \(strict\)$/, "d", ([, zone = ""], i18n) => i18n._(msg`Set ${zone} to Full (strict)`)],
  [
    /^Revert (\S+) to revision (\d+)$/,
    "kw",
    ([, name = "", revision = ""], i18n) => i18n._(msg`Revert ${name} to revision ${revision}`),
  ],
  [
    /^Use ([A-Za-z0-9][\w.-]*) as a connection$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Use ${name} as a connection`),
  ],
  [
    /^Pin the catalog ([A-Za-z0-9][\w.-]*) at (\S+)$/,
    "ww",
    ([, name = "", commit = ""], i18n) => i18n._(msg`Pin the catalog ${name} at ${commit}`),
  ],
  [
    /^Let (.+?) reach (\S+) on port (\d+)$/,
    "tkw",
    ([, who = "", name = "", port = ""], i18n) => i18n._(msg`Let ${who} reach ${name} on port ${port}`),
  ],
  [
    /^Hand over (.+?) from (.+?) on (\S+)$/,
    "ttk",
    ([, what = "", from = "", server = ""], i18n) => i18n._(msg`Hand over ${what} from ${from} on ${server}`),
  ],
  [
    /^Use ([A-Za-z0-9][\w.-]*) in this project$/,
    "w",
    ([, name = ""], i18n) => i18n._(msg`Use ${name} in this project`),
  ],
  [/^Scale (\S+) to 1 replica$/, "k", ([, name = ""], i18n) => i18n._(msg`Scale ${name} to 1 replica`)],
  [
    /^Scale (\S+) to (\d+) replicas$/,
    "kw",
    ([, name = "", count = ""], i18n) => i18n._(msg`Scale ${name} to ${count} replicas`),
  ],
  [/^Install updates on (.+?)$/, "l", ([, on = ""], i18n) => i18n._(msg`Install updates on ${on}`)],
  [/^Edit Compose stack (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Edit Compose stack ${name}`)],
  [/^Export Docker image$/, "", (_, i18n) => i18n._(msg`Export Docker image`)],
  [/^Delete the website (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Delete the website ${name}`)],
  [/^Create the project (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Create the project ${name}`)],
  [/^Change what (\S+) serves$/, "d", ([, domain = ""], i18n) => i18n._(msg`Change what ${domain} serves`)],
  [
    /^Serve (\S+), (\S+) and more from (.+?) again$/,
    "ddl",
    ([, first = "", second = "", servers = ""], i18n) =>
      i18n._(msg`Serve ${first}, ${second} and more from ${servers} again`),
  ],
  [
    /^Serve (.+?) from (.+?) again$/,
    "ll",
    ([, domains = "", servers = ""], i18n) => i18n._(msg`Serve ${domains} from ${servers} again`),
  ],
  [/^Build Docker image$/, "", (_, i18n) => i18n._(msg`Build Docker image`)],
  [/^Run a Compose file$/, "", (_, i18n) => i18n._(msg`Run a Compose file`)],
  [
    /^Add a (PostgreSQL|MySQL|MariaDB|Redis|Valkey|MongoDB|ClickHouse) replica on (\S+)$/,
    "wk",
    ([, engine = "", server = ""], i18n) => i18n._(msg`Add a ${engine} replica on ${server}`),
  ],
  [/^Allow pushes with ([A-Za-z0-9][\w.-]*)$/, "w", ([, login = ""], i18n) => i18n._(msg`Allow pushes with ${login}`)],
  [/^Close sign-ups to (\S+)$/, "k", ([, app = ""], i18n) => i18n._(msg`Close sign-ups to ${app}`)],
  [/^Delete the volume ([A-Za-z0-9][\w.-]*)$/, "w", ([, name = ""], i18n) => i18n._(msg`Delete the volume ${name}`)],
  [
    /^Make ([A-Za-z0-9][\w.-]*) on (\S+) a secret$/,
    "wk",
    ([, name = "", app = ""], i18n) => i18n._(msg`Make ${name} on ${app} a secret`),
  ],
  [/^Turn on HTTPS for (\S+)$/, "d", ([, domain = ""], i18n) => i18n._(msg`Turn on HTTPS for ${domain}`)],
  [/^Run (\S+) on a schedule$/, "k", ([, name = ""], i18n) => i18n._(msg`Run ${name} on a schedule`)],
  [/^Change the domain (\S+)$/, "d", ([, domain = ""], i18n) => i18n._(msg`Change the domain ${domain}`)],
  [/^Remove the domain (\S+)$/, "d", ([, domain = ""], i18n) => i18n._(msg`Remove the domain ${domain}`)],
  [/^Delete the domain (\S+)$/, "d", ([, domain = ""], i18n) => i18n._(msg`Delete the domain ${domain}`)],
  [
    /^Upgrade (\S+) from ([\w.+-]+) to ([\w.+-]+)$/,
    "kww",
    ([, project = "", from = "", to = ""], i18n) => i18n._(msg`Upgrade ${project} from ${from} to ${to}`),
  ],
  [
    /^Start ([A-Za-z0-9][\w.-]*) at boot on (.+?)$/,
    "wl",
    ([, unit = "", on = ""], i18n) => i18n._(msg`Start ${unit} at boot on ${on}`),
  ],
  [
    /^Import (\S+) into ([A-Za-z0-9][\w.-]*) on (\S+)$/,
    "wwk",
    ([, file = "", db = "", name = ""], i18n) => i18n._(msg`Import ${file} into ${db} on ${name}`),
  ],
  [
    /^Update (\S+)'s PHP to ([\w.+-]+)$/,
    "kw",
    ([, name = "", release = ""], i18n) => i18n._(msg`Update ${name}'s PHP to ${release}`),
  ],
  [
    /^Disconnect (\S+) from (.+?)$/,
    "kt",
    ([, name = "", network = ""], i18n) => i18n._(msg`Disconnect ${name} from ${network}`),
  ],
  [/^Push Docker image$/, "", (_, i18n) => i18n._(msg`Push Docker image`)],
  [
    /^Publish port (\d+) on (\S+)$/,
    "wk",
    ([, port = "", name = ""], i18n) => i18n._(msg`Publish port ${port} on ${name}`),
  ],
  [/^Stop sending (\S+) to (\S+)$/, "dd", ([, from = "", to = ""], i18n) => i18n._(msg`Stop sending ${from} to ${to}`)],
  [/^Add the website (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Add the website ${name}`)],
  [
    /^Start (.+?) again on (\S+)$/,
    "tk",
    ([, what = "", server = ""], i18n) => i18n._(msg`Start ${what} again on ${server}`),
  ],
  [
    /^Run (\S+) on (\S+) ([\w.+-]+), from (.+?)$/,
    "kwwt",
    ([, name = "", language = "", version = "", source = ""], i18n) =>
      i18n._(msg`Run ${name} on ${language} ${version}, from ${source}`),
  ],
  [/^Delete (\d+) websites$/, "w", ([, count = ""], i18n) => i18n._(msg`Delete ${count} websites`)],
  [/^Delete template ([A-Za-z0-9][\w.-]*)$/, "w", ([, name = ""], i18n) => i18n._(msg`Delete template ${name}`)],
  [/^Delete the task ([A-Za-z0-9][\w.-]*)$/, "w", ([, name = ""], i18n) => i18n._(msg`Delete the task ${name}`)],
  [/^Send backups to ([A-Za-z0-9][\w.-]*)$/, "w", ([, name = ""], i18n) => i18n._(msg`Send backups to ${name}`)],
  [
    /^Connect (\S+)'s (.+?) to (.+?)$/,
    "ktt",
    ([, project = "", what = "", connection = ""], i18n) => i18n._(msg`Connect ${project}'s ${what} to ${connection}`),
  ],
  [
    /^Roll back (\S+) to r(\d+)$/,
    "kw",
    ([, name = "", revision = ""], i18n) => i18n._(msg`Roll back ${name} to r${revision}`),
  ],
  [/^Add the domain (\S+)$/, "d", ([, domain = ""], i18n) => i18n._(msg`Add the domain ${domain}`)],
  [/^Add a free test address to (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Add a free test address to ${name}`)],
  [/^Restart stack (\S+)$/, "k", ([, stack = ""], i18n) => i18n._(msg`Restart stack ${stack}`)],
  [
    /^Roll back (\S+) to (\S+)$/,
    "kw",
    ([, name = "", target = ""], i18n) => i18n._(msg`Roll back ${name} to ${target}`),
  ],
  [/^Stop watching (\S+)$/, "d", ([, host = ""], i18n) => i18n._(msg`Stop watching ${host}`)],
  [
    /^Install (\S+) ([\w.+-]+) as (\S+)$/,
    "wwk",
    ([, app = "", version = "", project = ""], i18n) => i18n._(msg`Install ${app} ${version} as ${project}`),
  ],
  [
    /^Remove (.+?) from (\S+)$/,
    "tk",
    ([, companion = "", project = ""], i18n) => i18n._(msg`Remove ${companion} from ${project}`),
  ],
  [/^Remove (\S+) from (\S+)$/, "wk", ([, what = "", name = ""], i18n) => i18n._(msg`Remove ${what} from ${name}`)],
  [
    /^Update (\S+) to (\S+) ([\w.+-]+)$/,
    "kww",
    ([, name = "", language = "", release = ""], i18n) => i18n._(msg`Update ${name} to ${language} ${release}`),
  ],
  [
    /^Connect (\S+) to (.+?)$/,
    "kt",
    ([, name = "", connection = ""], i18n) => i18n._(msg`Connect ${name} to ${connection}`),
  ],
  [
    /^Use ([A-Za-z0-9][\w.-]*) for (\S+)'s (.+?)$/,
    "wkt",
    ([, choice = "", project = "", need = ""], i18n) => i18n._(msg`Use ${choice} for ${project}'s ${need}`),
  ],
  [
    /^Restart ([A-Za-z0-9][\w.-]*) on (.+?)$/,
    "wl",
    ([, unit = "", on = ""], i18n) => i18n._(msg`Restart ${unit} on ${on}`),
  ],
  [
    /^Disable ([A-Za-z0-9][\w.-]*) on (.+?)$/,
    "wl",
    ([, unit = "", on = ""], i18n) => i18n._(msg`Disable ${unit} on ${on}`),
  ],
  [/^Update (\S+) to (\S+)$/, "kw", ([, name = "", image = ""], i18n) => i18n._(msg`Update ${name} to ${image}`)],
  [/^Update (.+?) on (.+?)$/, "tl", ([, what = "", on = ""], i18n) => i18n._(msg`Update ${what} on ${on}`)],
  [/^Deploy (\S+) to (\S+)$/, "wk", ([, image = "", name = ""], i18n) => i18n._(msg`Deploy ${image} to ${name}`)],
  [
    /^Reload ([A-Za-z0-9][\w.-]*) on (.+?)$/,
    "wl",
    ([, unit = "", on = ""], i18n) => i18n._(msg`Reload ${unit} on ${on}`),
  ],
  [
    /^Enable ([A-Za-z0-9][\w.-]*) on (.+?)$/,
    "wl",
    ([, unit = "", on = ""], i18n) => i18n._(msg`Enable ${unit} on ${on}`),
  ],
  [
    /^Unmask ([A-Za-z0-9][\w.-]*) on (.+?)$/,
    "wl",
    ([, unit = "", on = ""], i18n) => i18n._(msg`Unmask ${unit} on ${on}`),
  ],
  [/^Rebalance (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Rebalance ${name}`)],
  [/^Point (\S+) at (\S+)$/, "kw", ([, app = "", address = ""], i18n) => i18n._(msg`Point ${app} at ${address}`)],
  [
    /^Start ([A-Za-z0-9][\w.-]*) on (.+?)$/,
    "wl",
    ([, unit = "", on = ""], i18n) => i18n._(msg`Start ${unit} on ${on}`),
  ],
  [/^Stop (.+?) on (\S+)$/, "tk", ([, what = "", server = ""], i18n) => i18n._(msg`Stop ${what} on ${server}`)],
  [/^Send (\S+) to (\S+)$/, "dk", ([, from = "", to = ""], i18n) => i18n._(msg`Send ${from} to ${to}`)],
  [
    /^Show ([A-Za-z0-9][\w.-]*) on (\S+)$/,
    "wk",
    ([, name = "", app = ""], i18n) => i18n._(msg`Show ${name} on ${app}`),
  ],
  [
    /^Send (\S+) to (\S+), and point (.+) at it$/,
    "dkl",
    ([, wanted = "", name = "", followsApp = ""], i18n) =>
      i18n._(msg`Send ${wanted} to ${name}, and point ${followsApp} at it`),
  ],
  [/^Send (\S+) to (\S+)$/, "dk", ([, domain = "", service = ""], i18n) => i18n._(msg`Send ${domain} to ${service}`)],
  [/^Uncordon (.+?)$/, "l", ([, on = ""], i18n) => i18n._(msg`Uncordon ${on}`)],
  [/^Stop ([A-Za-z0-9][\w.-]*) on (.+?)$/, "wl", ([, unit = "", on = ""], i18n) => i18n._(msg`Stop ${unit} on ${on}`)],
  [/^Mask ([A-Za-z0-9][\w.-]*) on (.+?)$/, "wl", ([, unit = "", on = ""], i18n) => i18n._(msg`Mask ${unit} on ${on}`)],
  [/^Restart (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Restart ${name}`)],
  [
    /^Restore sign-in for (\S+) on (.+)$/,
    "kl",
    ([, name = "", server = ""], i18n) => i18n._(msg`Restore sign-in for ${name} on ${server}`),
  ],
  [
    /^Restore sign-in for (\S+) after the agent restarted$/,
    "k",
    ([, name = ""], i18n) => i18n._(msg`Restore sign-in for ${name} after the agent restarted`),
  ],
  [/^Restore (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Restore ${name}`)],
  [/^Pin (\S+) to (.+?)$/, "kl", ([, name = "", servers = ""], i18n) => i18n._(msg`Pin ${name} to ${servers}`)],
  [
    /^Run (\S+) on (.+?) so it can reach (\S+) on the same server after the cache moves$/,
    "klk",
    ([, reader = "", target = "", cache = ""], i18n) =>
      i18n._(msg`Run ${reader} on ${target} so it can reach ${cache} on the same server after the cache moves`),
  ],
  [/^Run (\S+) as (\S+)$/, "wk", ([, image = "", name = ""], i18n) => i18n._(msg`Run ${image} as ${name}`)],
  [/^Reboot (.+?)$/, "l", ([, on = ""], i18n) => i18n._(msg`Reboot ${on}`)],
  [/^Resume (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Resume ${name}`)],
  [/^Cordon (.+?)$/, "l", ([, on = ""], i18n) => i18n._(msg`Cordon ${on}`)],
  [/^Label (.+?) (.+?)$/, "lt", ([, on = "", labels = ""], i18n) => i18n._(msg`Label ${on} ${labels}`)],
  [/^Pause (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Pause ${name}`)],
  [/^Drain (.+?)$/, "l", ([, on = ""], i18n) => i18n._(msg`Drain ${on}`)],
];

/** What the CLI calls a kind in a title, "Add the variable LOG_LEVEL", in the reader's words. */
const NOUNS: Readonly<Record<string, MessageDescriptor>> = {
  app: msg({ message: "app", context: "a kind of resource, in a change's title" }),
  domain: msg({ message: "domain", context: "a kind of resource, in a change's title" }),
  "uptime check": msg({ message: "uptime check", context: "a kind of resource, in a change's title" }),
  "alert rule": msg({ message: "alert rule", context: "a kind of resource, in a change's title" }),
  "alert channel": msg({ message: "alert channel", context: "a kind of resource, in a change's title" }),
  "DNS provider": msg({ message: "DNS provider", context: "a kind of resource, in a change's title" }),
  variable: msg({ message: "variable", context: "a kind of resource, in a change's title" }),
  secret: msg({ message: "secret", context: "a kind of resource, in a change's title" }),
  volume: msg({ message: "volume", context: "a kind of resource, in a change's title" }),
  task: msg({ message: "task", context: "a kind of resource, in a change's title" }),
  project: msg({ message: "project", context: "a kind of resource, in a change's title" }),
  environment: msg({ message: "environment", context: "a kind of resource, in a change's title" }),
  network: msg({ message: "network", context: "a kind of resource, in a change's title" }),
  drain: msg({ message: "log drain", context: "a kind of resource, in a change's title" }),
  connection: msg({ message: "connection", context: "a kind of resource, in a change's title" }),
  link: msg({ message: "link", context: "a kind of resource, in a change's title" }),
  certificate: msg({ message: "certificate", context: "a kind of resource, in a change's title" }),
  "registry login": msg({ message: "registry login", context: "a kind of resource, in a change's title" }),
  "backup destination": msg({ message: "backup destination", context: "a kind of resource, in a change's title" }),
  "backup policy": msg({ message: "backup policy", context: "a kind of resource, in a change's title" }),
  "catalog source": msg({ message: "catalog source", context: "a kind of resource, in a change's title" }),
  "firewall rule": msg({ message: "firewall rule", context: "a kind of resource, in a change's title" }),
  "firewall policy": msg({ message: "firewall policy", context: "a kind of resource, in a change's title" }),
  "sign-in provider": msg({ message: "sign-in provider", context: "a kind of resource, in a change's title" }),
  "GitLab connection": msg({ message: "GitLab connection", context: "a kind of resource, in a change's title" }),
  "GitHub App": msg({ message: "GitHub App", context: "a kind of resource, in a change's title" }),
  "SSH settings": msg({ message: "SSH settings", context: "a kind of resource, in a change's title" }),
  "database user": msg({ message: "database user", context: "a kind of resource, in a change's title" }),
  "server host": msg({ message: "server host", context: "a kind of resource, in a change's title" }),
  "automatic update schedule": msg({
    message: "automatic update schedule",
    context: "a kind of resource, in a change's title",
  }),
  "Docker daemon settings": msg({
    message: "Docker daemon settings",
    context: "a kind of resource, in a change's title",
  }),
  "app owner": msg({ message: "app owner", context: "a kind of resource, in a change's title" }),
  "deploy key": msg({ message: "deploy key", context: "a kind of resource, in a change's title" }),
  database: msg({ message: "database", context: "a kind of resource, in a change's title" }),
  "database replica": msg({ message: "database replica", context: "a kind of resource, in a change's title" }),
  "Compose template": msg({ message: "Compose template", context: "a kind of resource, in a change's title" }),
  container: msg({ message: "container", context: "a kind of resource, in a change's title" }),
  "private network": msg({ message: "private network", context: "a kind of resource, in a change's title" }),
  "cloud project": msg({ message: "cloud project", context: "a kind of resource, in a change's title" }),
  "cloud server": msg({ message: "cloud server", context: "a kind of resource, in a change's title" }),
  "fleet entry": msg({ message: "fleet entry", context: "a kind of resource, in a change's title" }),
  "fail2ban jail": msg({ message: "fail2ban jail", context: "a kind of resource, in a change's title" }),
  "alert check": msg({ message: "uptime check", context: "a kind of resource, in a change's title" }),
};

const legacyNouns: Readonly<Record<string, string>> = {
  "signin provider": "sign-in provider",
  "gitlab connection": "GitLab connection",
  "github app": "GitHub App",
  "ssh config": "SSH settings",
  "docker daemon": "Docker daemon settings",
  "git deploy_key": "deploy key",
  "database logical": "database",
  "fleet mesh": "private network",
  "compose template": "Compose template",
};

const NOUN = new RegExp(
  `^(Add|Change|Remove|Delete) the (${[...Object.keys(NOUNS), ...Object.keys(legacyNouns)]
    .sort((a, b) => b.length - a.length)
    .join("|")}) ([A-Za-z0-9][\\w.-]*)$`,
);

/** The CLI's "Add the variable LOG_LEVEL", "Remove the alert rule high-cpu" (apicli's changeSummary). */
function nounTitle(summary: string, i18n: I18n): string | undefined {
  const m = NOUN.exec(summary);
  if (!m) return undefined;
  const [, verb = "", kind = "", name = ""] = m;
  return nounPhrase(verb, legacyNouns[kind] ?? kind, name, i18n);
}

const PRODUCT_NOUNS: Readonly<Record<string, string>> = {
  service: "app",
  route: "domain",
  "updates.schedule": "automatic update schedule",
  "alert.check": "uptime check",
  "dns.provider": "DNS provider",
};

/** A generated resource action, named by its stable kind and verb. */
export function resourceActionText(verb: string, kind: string, name: string, i18n: I18n): string | undefined {
  const stored = PRODUCT_NOUNS[kind] ?? kind.replaceAll(".", " ");
  const noun = legacyNouns[stored] ?? stored;
  switch (verb) {
    case "create":
      return nounPhrase("Add", noun, name, i18n);
    case "update":
      return nounPhrase("Change", noun, name, i18n);
    case "delete":
      if (kind === "service") return i18n._(msg`Delete ${name}`);
      return nounPhrase(
        ["task", "volume", "project", "environment"].includes(kind) ? "Delete" : "Remove",
        noun,
        name,
        i18n,
      );
  }
}

function nounPhrase(verb: string, kind: string, name: string, i18n: I18n): string | undefined {
  if (!Object.hasOwn(NOUNS, kind)) return undefined;
  const said = NOUNS[kind];
  if (!said) return undefined;
  const word = i18n._(said);
  // In Chinese the template joins a Han noun to the verb. An initial Latin
  // word, as in DNS 服务商, needs a space at that boundary.
  const noun =
    /^\p{Script=Latin}/u.test(word) &&
    ["Hans", "Hant", "Hani"].includes(new Intl.Locale(i18n.locale).maximize().script ?? "")
      ? ` ${word}`
      : word;
  switch (verb) {
    case "Add":
      return i18n._(msg`Add the ${noun} ${name}`);
    case "Change":
      return i18n._(msg`Change the ${noun} ${name}`);
    case "Remove":
      return i18n._(msg`Remove the ${noun} ${name}`);
  }
  return i18n._(msg`Delete the ${noun} ${name}`);
}

/** Labels set on servers (the control plane's labelsSummary): "Label web-1, web-2 region=eu, without pool". */
function labelTitle(summary: string, i18n: I18n, known: KnownNames): string | undefined {
  const m = /^Label (.+?) ((?:\S+=\S*)(?: \S+=\S*)*(?:, without .+)?|without .+)$/.exec(summary);
  if (!m) return undefined;
  const [, on = "", parts = ""] = m;
  if (!on.split(", ").every((name) => known.has(name))) return undefined;
  const labels = parts
    .split(", ")
    .map((part) => {
      if (!part.startsWith("without ")) return part;
      const keys = part.slice("without ".length);
      return i18n._(msg`without ${keys}`);
    })
    .join(i18n._(msg({ message: ", ", context: "between the labels a change's title sets" })));
  return i18n._(msg`Label ${on} ${labels}`);
}

/** The shortest, which take a name alone: tried last, so a longer template wins. */
const LAST: readonly [RegExp, Slots, Say][] = [
  [/^Add (\S+) to (\S+)$/, "kk", ([, name = "", project = ""], i18n) => i18n._(msg`Add ${name} to ${project}`)],
  [/^Add (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Add ${name}`)],
  [/^Remove (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Remove ${name}`)],
  [/^Delete (\S+)$/, "k", ([, name = ""], i18n) => i18n._(msg`Delete ${name}`)],
  [/^Move (\S+) to (.+?)$/, "kl", ([, name = "", to = ""], i18n) => i18n._(msg`Move ${name} to ${to}`)],
];

function fromTable(table: readonly [RegExp, Slots, Say][], summary: string, i18n: I18n, known: KnownNames) {
  for (const [pattern, slots, say] of table) {
    const m = pattern.exec(summary);
    if (m && fits(m, slots, known)) return say(m, i18n);
  }
  return undefined;
}

/**
 * A change's title in the reader's language, from the template that made it, or undefined where none did. An
 * undo's and a rollback's carry the title of what they undo, worded in turn.
 */
export function summaryInWords(summary: string, i18n: I18n, known: KnownNames = NO_NAMES): string | undefined {
  const undo = /^Undo: (.+)$/.exec(summary);
  if (undo) {
    // The prefix is Dockwell's; what it undoes is worded only where its template is, and else kept as typed.
    const reverted = summaryInWords(undo[1] ?? "", i18n, known) ?? undo[1] ?? "";
    return i18n._(msg`Undo: ${reverted}`);
  }
  const back = /^Roll back (.+)$/.exec(summary);
  const inner = back ? summaryInWords(back[1] ?? "", i18n, known) : undefined;
  if (inner) return i18n._(msg`Roll back ${inner}`);
  return (
    fromTable(TEMPLATES, summary, i18n, known) ??
    labelTitle(summary, i18n, known) ??
    nounTitle(summary, i18n) ??
    fromTable(LAST, summary, i18n, known) ??
    olderRestoreTime(summary, i18n)
  );
}

/**
 * An older restore title whose names the panel no longer knows, as of a project since
 * deleted: it stays in its own words, with its UTC time said in the reader's zone all
 * the same (the review's L4). Undefined for anything else.
 */
function olderRestoreTime(summary: string, i18n: I18n): string | undefined {
  const m = /^(Restore \S+ as \S+, from its backup of )(.+)$/.exec(summary);
  if (!m) return undefined;
  const when = inReadersZone(m[2] ?? "", i18n.locale);
  return when === m[2] ? undefined : `${m[1]}${when}`;
}

/** Titles for a reviewed push-hook credential or provider change. */
export function gitHookSummaryText(verb: string, name: string, i18n: I18n): string | undefined {
  if (!name && verb !== "resume_all") return undefined;
  switch (verb) {
    case "create":
      return i18n._(msg`Turn on deploy on push for ${name}`);
    case "rotate":
      return i18n._(msg`Rotate the push secret for ${name}`);
    case "delete":
      return i18n._(msg`Turn off deploy on push for ${name}`);
    case "manual":
      return i18n._(msg`Set up the push webhook for ${name} by hand`);
    case "resume":
      return i18n._(msg`Resume the GitLab webhook for ${name}`);
    case "resume_all":
      return i18n._(msg`Resume GitLab webhooks`);
    case "retry":
      return i18n._(msg`Retry the GitLab webhook for ${name}`);
    case "forget":
      return i18n._(msg`Forget the GitLab webhook for ${name}`);
    case "role":
      return i18n._(msg`Change deploy approval for ${name}`);
    default:
      return undefined;
  }
}
