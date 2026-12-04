// SPDX-License-Identifier: AGPL-3.0-only

import type { I18n, MessageDescriptor } from "@lingui/core";
import { msg } from "@lingui/core/macro";

/*
 * A change's title in the reader's language (#1049, H1, and its review's M1). The control plane, the CLI and the
 * panel each title a change in English when they plan it, from a fixed template; this words each template again
 * for whoever reads it. A title no template matches is someone's own words, and stays as they wrote them.
 *
 * Each name slot takes only what such a name can be: a name is one word, a domain has a dot, an engine is one
 * Dockwell runs, so a sentence someone typed that happens to start the same way isn't taken apart (the review's
 * L5). summaries.test.ts reads every template in the sources, and fails on one this doesn't word.
 */

type Say = (m: RegExpExecArray, i18n: I18n) => string;

/** Most specific first: the first that matches words it. */
const TEMPLATES: readonly [RegExp, Say][] = [
  [/^Add the website (.+)$/, ([, name = ""], i18n) => i18n._(msg`Add the website ${name}`)],
  [
    /^Upgrade the agent on (.+) to (\S+)$/,
    ([, on = "", version = ""], i18n) => i18n._(msg`Upgrade the agent on ${on} to ${version}`),
  ],
  [
    /^Upgrade the agents on (.+) to (\S+)$/,
    ([, on = "", version = ""], i18n) => i18n._(msg`Upgrade the agents on ${on} to ${version}`),
  ],
  [/^Scale ([A-Za-z0-9][\w.-]*) to 1 replica$/, ([, name = ""], i18n) => i18n._(msg`Scale ${name} to 1 replica`)],
  [
    /^Scale ([A-Za-z0-9][\w.-]*) to (\d+) replicas$/,
    ([, name = "", count = ""], i18n) => i18n._(msg`Scale ${name} to ${count} replicas`),
  ],
  [
    /^Serve (.+?) from (.+?) again$/,
    ([, domains = "", servers = ""], i18n) => i18n._(msg`Serve ${domains} from ${servers} again`),
  ],
  [
    /^Disconnect ([A-Za-z0-9][\w.-]*) from (.+?), keeping its values but its keys: (.+?) go, and the app runs without them$/,
    ([, app = "", connection = "", keys = ""], i18n) =>
      i18n._(
        msg`Disconnect ${app} from ${connection}, keeping its values but its keys: ${keys} go, and the app runs without them`,
      ),
  ],
  [
    /^Move what's installed from the catalog built into Dockwell to the catalog ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) =>
      i18n._(msg`Move what's installed from the catalog built into Dockwell to the catalog ${name}`),
  ],
  [
    /^Update ([A-Za-z0-9][\w.-]*) to its catalog's newer release on its own, in its window$/,
    ([, name = ""], i18n) => i18n._(msg`Update ${name} to its catalog's newer release on its own, in its window`),
  ],
  [
    /^Update ([A-Za-z0-9][\w.-]*) to the newest build of (\S+) on its own, in its window$/,
    ([, name = "", image = ""], i18n) =>
      i18n._(msg`Update ${name} to the newest build of ${image} on its own, in its window`),
  ],
  [
    /^Show the values installed apps set that aren't secrets$/,
    (_, i18n) => i18n._(msg`Show the values installed apps set that aren't secrets`),
  ],
  [
    /^Build settings name ([A-Za-z0-9][\w.-]*) by its ID, for its rename to ([A-Za-z0-9][\w.-]*)$/,
    ([, was = "", now = ""], i18n) => i18n._(msg`Build settings name ${was} by its ID, for its rename to ${now}`),
  ],
  [
    /^Accept changed SSH host key for deploy key ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Accept changed SSH host key for deploy key ${name}`),
  ],
  [
    /^Set up the default project and environment$/,
    (_, i18n) => i18n._(msg`Set up the default project and environment`),
  ],
  [
    /^Keep the changes made to ([A-Za-z0-9][\w.-]*) outside Dockwell$/,
    ([, name = ""], i18n) => i18n._(msg`Keep the changes made to ${name} outside Dockwell`),
  ],
  [
    /^Stop waiting for removed servers to serve (.+?)$/,
    ([, domains = ""], i18n) => i18n._(msg`Stop waiting for removed servers to serve ${domains}`),
  ],
  [
    /^Stop backing up ([A-Za-z0-9][\w.-]*)'s database on a schedule$/,
    ([, need = ""], i18n) => i18n._(msg`Stop backing up ${need}'s database on a schedule`),
  ],
  [
    /^Add Dockwell's own catalog, following (\S+)$/,
    ([, branch = ""], i18n) => i18n._(msg`Add Dockwell's own catalog, following ${branch}`),
  ],
  [
    /^Put the record for (\S+) back at Cloudflare$/,
    ([, name = ""], i18n) => i18n._(msg`Put the record for ${name} back at Cloudflare`),
  ],
  [/^Select measured private network paths$/, (_, i18n) => i18n._(msg`Select measured private network paths`)],
  [
    /^Disconnect ([A-Za-z0-9][\w.-]*) from (.+?), keeping its values$/,
    ([, app = "", connection = ""], i18n) => i18n._(msg`Disconnect ${app} from ${connection}, keeping its values`),
  ],
  [
    /^Add the user ([A-Za-z0-9][\w.-]*) to ([A-Za-z0-9][\w.-]*), with the database ([A-Za-z0-9][\w.-]*)$/,
    ([, user = "", name = "", db = ""], i18n) => i18n._(msg`Add the user ${user} to ${name}, with the database ${db}`),
  ],
  [
    /^Delete database ([A-Za-z0-9][\w.-]*) from ([A-Za-z0-9][\w.-]*) \(keeps user ([A-Za-z0-9][\w.-]*)\)$/,
    ([, db = "", name = "", user = ""], i18n) => i18n._(msg`Delete database ${db} from ${name} (keeps user ${user})`),
  ],
  [
    /^Delete database ([A-Za-z0-9][\w.-]*) and its user ([A-Za-z0-9][\w.-]*) from ([A-Za-z0-9][\w.-]*)$/,
    ([, db = "", user = "", name = ""], i18n) => i18n._(msg`Delete database ${db} and its user ${user} from ${name}`),
  ],
  [
    /^Create database ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*) with new user ([A-Za-z0-9][\w.-]*)$/,
    ([, db = "", name = "", user = ""], i18n) => i18n._(msg`Create database ${db} on ${name} with new user ${user}`),
  ],
  [
    /^Restore ([A-Za-z0-9][\w.-]*) as ([A-Za-z0-9][\w.-]*), from its backup of (.+?)$/,
    ([, name = "", into = "", when = ""], i18n) => i18n._(msg`Restore ${name} as ${into}, from its backup of ${when}`),
  ],
  [
    /^Pin SSH host key for deploy key ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Pin SSH host key for deploy key ${name}`),
  ],
  [/^Review the fleet private network$/, (_, i18n) => i18n._(msg`Review the fleet private network`)],
  [
    /^Update ([A-Za-z0-9][\w.-]*) to the newest build of (.+?)$/,
    ([, name = "", image = ""], i18n) => i18n._(msg`Update ${name} to the newest build of ${image}`),
  ],
  [/^Set up the default alert rules$/, (_, i18n) => i18n._(msg`Set up the default alert rules`)],
  [
    /^Use automatic certificate for ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, domain = ""], i18n) => i18n._(msg`Use automatic certificate for ${domain}`),
  ],
  [
    /^Upload custom certificate for ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, domain = ""], i18n) => i18n._(msg`Upload custom certificate for ${domain}`),
  ],
  [
    /^Delete Compose workloads from ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Delete Compose workloads from ${name}`),
  ],
  [
    /^Create database ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*) owned by ([A-Za-z0-9][\w.-]*)$/,
    ([, db = "", name = "", user = ""], i18n) => i18n._(msg`Create database ${db} on ${name} owned by ${user}`),
  ],
  [
    /^Change the build registry for (.+?)$/,
    ([, label = ""], i18n) => i18n._(msg`Change the build registry for ${label}`),
  ],
  [
    /^Stop backing up ([A-Za-z0-9][\w.-]*) on a schedule$/,
    ([, volume = ""], i18n) => i18n._(msg`Stop backing up ${volume} on a schedule`),
  ],
  [
    /^Remove the GitLab connection ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Remove the GitLab connection ${name}`),
  ],
  [/^Install security updates on (.+)$/, ([, on = ""], i18n) => i18n._(msg`Install security updates on ${on}`)],
  [
    /^Connect ([A-Za-z0-9][\w.-]*) to ([A-Za-z0-9][\w.-]*), taking on ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*)$/,
    ([, app = "", database = "", user = "", db = ""], i18n) =>
      i18n._(msg`Connect ${app} to ${database}, taking on ${user} on ${db}`),
  ],
  [/^Change the build server for (.+?)$/, ([, label = ""], i18n) => i18n._(msg`Change the build server for ${label}`)],
  [
    /^Remove (\d+) firewall rules from ([A-Za-z0-9][\w.-]*)$/,
    ([, count = "", name = ""], i18n) => i18n._(msg`Remove ${count} firewall rules from ${name}`),
  ],
  [
    /^Remove the sign-in provider ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Remove the sign-in provider ${name}`),
  ],
  [
    /^Update ([A-Za-z0-9][\w.-]*) from a Compose file$/,
    ([, name = ""], i18n) => i18n._(msg`Update ${name} from a Compose file`),
  ],
  [/^Import Docker image archive$/, (_, i18n) => i18n._(msg`Import Docker image archive`)],
  [
    /^Move the catalog ([A-Za-z0-9][\w.-]*) from (\S+) to (\S+)$/,
    ([, name = "", from = "", to = ""], i18n) => i18n._(msg`Move the catalog ${name} from ${from} to ${to}`),
  ],
  [
    /^Change the password of (.+?) in ([A-Za-z0-9][\w.-]*)$/,
    ([, user = "", name = ""], i18n) => i18n._(msg`Change the password of ${user} in ${name}`),
  ],
  [
    /^Make ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*) a shared variable$/,
    ([, name = "", app = ""], i18n) => i18n._(msg`Make ${name} on ${app} a shared variable`),
  ],
  [
    /^Keep ([A-Za-z0-9][\w.-]*)'s new owner password$/,
    ([, project = ""], i18n) => i18n._(msg`Keep ${project}'s new owner password`),
  ],
  [
    /^Import (\d+) firewall rules on ([A-Za-z0-9][\w.-]*)$/,
    ([, count = "", name = ""], i18n) => i18n._(msg`Import ${count} firewall rules on ${name}`),
  ],
  [
    /^Remove the registry login ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Remove the registry login ${name}`),
  ],
  [
    /^Stop writing the ([A-Za-z0-9][\w.-]*) jail on ([A-Za-z0-9][\w.-]*)$/,
    ([, jail = "", name = ""], i18n) => i18n._(msg`Stop writing the ${jail} jail on ${name}`),
  ],
  [
    /^Settle ([A-Za-z0-9][\w.-]*): its owner exists$/,
    ([, project = ""], i18n) => i18n._(msg`Settle ${project}: its owner exists`),
  ],
  [
    /^Have the catalog ([A-Za-z0-9][\w.-]*) follow (\S+)$/,
    ([, name = "", branch = ""], i18n) => i18n._(msg`Have the catalog ${name} follow ${branch}`),
  ],
  [
    /^Back up ([A-Za-z0-9][\w.-]*)'s database daily$/,
    ([, need = ""], i18n) => i18n._(msg`Back up ${need}'s database daily`),
  ],
  [
    /^Remove the alert channel ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Remove the alert channel ${name}`),
  ],
  [
    /^Remove the database user ([A-Za-z0-9][\w.-]*)$/,
    ([, who = ""], i18n) => i18n._(msg`Remove the database user ${who}`),
  ],
  [
    /^Replace lost replica of ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Replace lost replica of ${name}`),
  ],
  [/^Disconnect Hetzner Cloud$/, (_, i18n) => i18n._(msg`Disconnect Hetzner Cloud`)],
  [
    /^Serve ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?) from every server$/,
    ([, domain = ""], i18n) => i18n._(msg`Serve ${domain} from every server`),
  ],
  [
    /^Run ([A-Za-z0-9][\w.-]*) from a Compose file$/,
    ([, name = ""], i18n) => i18n._(msg`Run ${name} from a Compose file`),
  ],
  [
    /^Promote the (PostgreSQL|MySQL|MariaDB|Redis|Valkey|MongoDB|ClickHouse) replica on ([A-Za-z0-9][\w.-]*)$/,
    ([, engine = "", server = ""], i18n) => i18n._(msg`Promote the ${engine} replica on ${server}`),
  ],
  [
    /^Forget ([A-Za-z0-9][\w.-]*)'s owner password$/,
    ([, app = ""], i18n) => i18n._(msg`Forget ${app}'s owner password`),
  ],
  [
    /^Remove the DNS provider ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Remove the DNS provider ${name}`),
  ],
  [
    /^Stop sending backups to ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Stop sending backups to ${name}`),
  ],
  [
    /^Switch (\d+) websites to PHP ([\w.+-]+)$/,
    ([, count = "", php = ""], i18n) => i18n._(msg`Switch ${count} websites to PHP ${php}`),
  ],
  [
    /^Update SSH settings on ([A-Za-z0-9][\w.-]*)$/,
    ([, server = ""], i18n) => i18n._(msg`Update SSH settings on ${server}`),
  ],
  [
    /^Deploy (\S+) to ([A-Za-z0-9][\w.-]*), pushed to (\S+)$/,
    ([, commit = "", name = "", ref = ""], i18n) => i18n._(msg`Deploy ${commit} to ${name}, pushed to ${ref}`),
  ],
  [/^Set Docker log rotation$/, (_, i18n) => i18n._(msg`Set Docker log rotation`)],
  [
    /^Remove the (PostgreSQL|MySQL|MariaDB|Redis|Valkey|MongoDB|ClickHouse) replica on ([A-Za-z0-9][\w.-]*)$/,
    ([, engine = "", server = ""], i18n) => i18n._(msg`Remove the ${engine} replica on ${server}`),
  ],
  [
    /^Change the password of ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Change the password of ${name}`),
  ],
  [
    /^Add backup destination ([A-Za-z0-9][\w.-]*)$/,
    ([, name = ""], i18n) => i18n._(msg`Add backup destination ${name}`),
  ],
  [/^Put (\S+) back at Cloudflare$/, ([, name = ""], i18n) => i18n._(msg`Put ${name} back at Cloudflare`)],
  [/^Add each server's host$/, (_, i18n) => i18n._(msg`Add each server's host`)],
  [
    /^Serve ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?) from one server$/,
    ([, domain = ""], i18n) => i18n._(msg`Serve ${domain} from one server`),
  ],
  [
    /^Add the catalog ([A-Za-z0-9][\w.-]*) from (\S+)$/,
    ([, name = "", repository = ""], i18n) => i18n._(msg`Add the catalog ${name} from ${repository}`),
  ],
  [
    /^Delete database ([A-Za-z0-9][\w.-]*) from ([A-Za-z0-9][\w.-]*)$/,
    ([, db = "", name = ""], i18n) => i18n._(msg`Delete database ${db} from ${name}`),
  ],
  [/^Change the connection ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Change the connection ${name}`)],
  [/^Remove the connection ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Remove the connection ${name}`)],
  [
    /^Remove the rule ([A-Za-z0-9][\w.-]*) from ([A-Za-z0-9][\w.-]*)$/,
    ([, rule = "", name = ""], i18n) => i18n._(msg`Remove the rule ${rule} from ${name}`),
  ],
  [/^Run ([A-Za-z0-9][\w.-]*) as a Dockwell app$/, ([, app = ""], i18n) => i18n._(msg`Run ${app} as a Dockwell app`)],
  [/^Use ([A-Za-z0-9][\w.-]*) for every project$/, ([, name = ""], i18n) => i18n._(msg`Use ${name} for every project`)],
  [/^Connect Hetzner Cloud$/, (_, i18n) => i18n._(msg`Connect Hetzner Cloud`)],
  [
    /^Connect ([A-Za-z0-9][\w.-]*) to ([A-Za-z0-9][\w.-]*), as ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*)$/,
    ([, app = "", database = "", user = "", db = ""], i18n) =>
      i18n._(msg`Connect ${app} to ${database}, as ${user} on ${db}`),
  ],
  [/^Use Compose template ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Use Compose template ${name}`)],
  [
    /^Send ([A-Za-z0-9][\w.-]*)'s mail through (.+?)$/,
    ([, project = "", connection = ""], i18n) => i18n._(msg`Send ${project}'s mail through ${connection}`),
  ],
  [
    /^Move the website ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?) to ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, main = "", typed = ""], i18n) => i18n._(msg`Move the website ${main} to ${typed}`),
  ],
  [
    /^Set ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?) to Full \(strict\)$/,
    ([, zone = ""], i18n) => i18n._(msg`Set ${zone} to Full (strict)`),
  ],
  [
    /^Revert ([A-Za-z0-9][\w.-]*) to revision (\d+)$/,
    ([, name = "", revision = ""], i18n) => i18n._(msg`Revert ${name} to revision ${revision}`),
  ],
  [/^Use (.+?) as a connection$/, ([, name = ""], i18n) => i18n._(msg`Use ${name} as a connection`)],
  [
    /^Pin the catalog ([A-Za-z0-9][\w.-]*) at (\S+)$/,
    ([, name = "", commit = ""], i18n) => i18n._(msg`Pin the catalog ${name} at ${commit}`),
  ],
  [
    /^Let (.+?) reach ([A-Za-z0-9][\w.-]*) on port (\d+)$/,
    ([, who = "", name = "", port = ""], i18n) => i18n._(msg`Let ${who} reach ${name} on port ${port}`),
  ],
  [
    /^Hand over (.+?) from (.+?) on ([A-Za-z0-9][\w.-]*)$/,
    ([, what = "", from = "", server = ""], i18n) => i18n._(msg`Hand over ${what} from ${from} on ${server}`),
  ],
  [/^Use ([A-Za-z0-9][\w.-]*) in this project$/, ([, name = ""], i18n) => i18n._(msg`Use ${name} in this project`)],
  [/^Install updates on (.+)$/, ([, on = ""], i18n) => i18n._(msg`Install updates on ${on}`)],
  [/^Edit Compose stack ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Edit Compose stack ${name}`)],
  [/^Export Docker image$/, (_, i18n) => i18n._(msg`Export Docker image`)],
  [/^Delete the website (.+?)$/, ([, name = ""], i18n) => i18n._(msg`Delete the website ${name}`)],
  [/^Create the project ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Create the project ${name}`)],
  [/^Build Docker image$/, (_, i18n) => i18n._(msg`Build Docker image`)],
  [/^Run a Compose file$/, (_, i18n) => i18n._(msg`Run a Compose file`)],
  [
    /^Add a (PostgreSQL|MySQL|MariaDB|Redis|Valkey|MongoDB|ClickHouse) replica on ([A-Za-z0-9][\w.-]*)$/,
    ([, engine = "", server = ""], i18n) => i18n._(msg`Add a ${engine} replica on ${server}`),
  ],
  [/^Allow pushes with ([A-Za-z0-9][\w.-]*)$/, ([, login = ""], i18n) => i18n._(msg`Allow pushes with ${login}`)],
  [/^Close sign-ups to ([A-Za-z0-9][\w.-]*)$/, ([, app = ""], i18n) => i18n._(msg`Close sign-ups to ${app}`)],
  [/^Delete the volume ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Delete the volume ${name}`)],
  [
    /^Make ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*) a secret$/,
    ([, name = "", app = ""], i18n) => i18n._(msg`Make ${name} on ${app} a secret`),
  ],
  [
    /^Turn on HTTPS for ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, domain = ""], i18n) => i18n._(msg`Turn on HTTPS for ${domain}`),
  ],
  [/^Run ([A-Za-z0-9][\w.-]*) on a schedule$/, ([, name = ""], i18n) => i18n._(msg`Run ${name} on a schedule`)],
  [
    /^Change the domain ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, domain = ""], i18n) => i18n._(msg`Change the domain ${domain}`),
  ],
  [
    /^Remove the domain ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, domain = ""], i18n) => i18n._(msg`Remove the domain ${domain}`),
  ],
  [
    /^Delete the domain ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, domain = ""], i18n) => i18n._(msg`Delete the domain ${domain}`),
  ],
  [
    /^Import (\S+) into ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*)$/,
    ([, file = "", db = "", name = ""], i18n) => i18n._(msg`Import ${file} into ${db} on ${name}`),
  ],
  [
    /^Update ([A-Za-z0-9][\w.-]*)'s PHP to ([\w.+-]+)$/,
    ([, name = "", release = ""], i18n) => i18n._(msg`Update ${name}'s PHP to ${release}`),
  ],
  [
    /^Disconnect ([A-Za-z0-9][\w.-]*) from (.+?)$/,
    ([, name = "", network = ""], i18n) => i18n._(msg`Disconnect ${name} from ${network}`),
  ],
  [/^Push Docker image$/, (_, i18n) => i18n._(msg`Push Docker image`)],
  [
    /^Publish port (\d+) on ([A-Za-z0-9][\w.-]*)$/,
    ([, port = "", name = ""], i18n) => i18n._(msg`Publish port ${port} on ${name}`),
  ],
  [
    /^Stop sending ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?) to ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, from = "", to = ""], i18n) => i18n._(msg`Stop sending ${from} to ${to}`),
  ],
  [
    /^Start (.+?) again on ([A-Za-z0-9][\w.-]*)$/,
    ([, what = "", server = ""], i18n) => i18n._(msg`Start ${what} again on ${server}`),
  ],
  [
    /^Run ([A-Za-z0-9][\w.-]*) on (\S+) ([\w.+-]+), from (.+?)$/,
    ([, name = "", language = "", version = "", source = ""], i18n) =>
      i18n._(msg`Run ${name} on ${language} ${version}, from ${source}`),
  ],
  [/^Delete (\d+) websites$/, ([, count = ""], i18n) => i18n._(msg`Delete ${count} websites`)],
  [/^Delete template ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Delete template ${name}`)],
  [/^Delete the task ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Delete the task ${name}`)],
  [/^Send backups to ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Send backups to ${name}`)],
  [
    /^Connect ([A-Za-z0-9][\w.-]*)'s (.+?) to (.+?)$/,
    ([, project = "", what = "", connection = ""], i18n) => i18n._(msg`Connect ${project}'s ${what} to ${connection}`),
  ],
  [
    /^Roll back ([A-Za-z0-9][\w.-]*) to r(\d+)$/,
    ([, name = "", revision = ""], i18n) => i18n._(msg`Roll back ${name} to r${revision}`),
  ],
  [
    /^Add the domain ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?)$/,
    ([, domain = ""], i18n) => i18n._(msg`Add the domain ${domain}`),
  ],
  [/^Restart stack (.+?)$/, ([, stack = ""], i18n) => i18n._(msg`Restart stack ${stack}`)],
  [
    /^Roll back ([A-Za-z0-9][\w.-]*) to (.+?)$/,
    ([, name = "", target = ""], i18n) => i18n._(msg`Roll back ${name} to ${target}`),
  ],
  [/^Stop watching (\S+)$/, ([, host = ""], i18n) => i18n._(msg`Stop watching ${host}`)],
  [
    /^Install (\S+) ([\w.+-]+) as ([A-Za-z0-9][\w.-]*)$/,
    ([, app = "", version = "", project = ""], i18n) => i18n._(msg`Install ${app} ${version} as ${project}`),
  ],
  [
    /^Remove (.+?) from ([A-Za-z0-9][\w.-]*)$/,
    ([, companion = "", project = ""], i18n) => i18n._(msg`Remove ${companion} from ${project}`),
  ],
  [
    /^Remove (\S+) from ([A-Za-z0-9][\w.-]*)$/,
    ([, what = "", name = ""], i18n) => i18n._(msg`Remove ${what} from ${name}`),
  ],
  [
    /^Update ([A-Za-z0-9][\w.-]*) to (\S+) ([\w.+-]+)$/,
    ([, name = "", language = "", release = ""], i18n) => i18n._(msg`Update ${name} to ${language} ${release}`),
  ],
  [
    /^Connect ([A-Za-z0-9][\w.-]*) to (.+?)$/,
    ([, name = "", connection = ""], i18n) => i18n._(msg`Connect ${name} to ${connection}`),
  ],
  [
    /^Use (.+?) for ([A-Za-z0-9][\w.-]*)'s (.+?)$/,
    ([, choice = "", project = "", need = ""], i18n) => i18n._(msg`Use ${choice} for ${project}'s ${need}`),
  ],
  [
    /^Update ([A-Za-z0-9][\w.-]*) to (\S+)$/,
    ([, name = "", image = ""], i18n) => i18n._(msg`Update ${name} to ${image}`),
  ],
  [/^Update (.+?) on (.+)$/, ([, what = "", on = ""], i18n) => i18n._(msg`Update ${what} on ${on}`)],
  [
    /^Deploy (\S+) to ([A-Za-z0-9][\w.-]*)$/,
    ([, image = "", name = ""], i18n) => i18n._(msg`Deploy ${image} to ${name}`),
  ],
  [/^Rebalance ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Rebalance ${name}`)],
  [
    /^Point ([A-Za-z0-9][\w.-]*) at (\S+)$/,
    ([, app = "", address = ""], i18n) => i18n._(msg`Point ${app} at ${address}`),
  ],
  [
    /^Stop (.+?) on ([A-Za-z0-9][\w.-]*)$/,
    ([, what = "", server = ""], i18n) => i18n._(msg`Stop ${what} on ${server}`),
  ],
  [
    /^Send ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?) to ([A-Za-z0-9][\w.-]*)$/,
    ([, from = "", to = ""], i18n) => i18n._(msg`Send ${from} to ${to}`),
  ],
  [
    /^Show ([A-Za-z0-9][\w.-]*) on ([A-Za-z0-9][\w.-]*)$/,
    ([, name = "", app = ""], i18n) => i18n._(msg`Show ${name} on ${app}`),
  ],
  [
    /^Send ([A-Za-z0-9*][\w.*-]*\.[\w-]+(?:\/\S*)?) to ([A-Za-z0-9][\w.-]*)$/,
    ([, domain = "", service = ""], i18n) => i18n._(msg`Send ${domain} to ${service}`),
  ],
  [/^Restart ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Restart ${name}`)],
  [/^Restore ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Restore ${name}`)],
  [
    /^Pin ([A-Za-z0-9][\w.-]*) to (.+?)$/,
    ([, name = "", servers = ""], i18n) => i18n._(msg`Pin ${name} to ${servers}`),
  ],
  [/^Run (\S+) as ([A-Za-z0-9][\w.-]*)$/, ([, image = "", name = ""], i18n) => i18n._(msg`Run ${image} as ${name}`)],
  [/^Reboot (.+)$/, ([, on = ""], i18n) => i18n._(msg`Reboot ${on}`)],
  [/^Resume (\S+)$/, ([, name = ""], i18n) => i18n._(msg`Resume ${name}`)],
  [/^Pause (\S+)$/, ([, name = ""], i18n) => i18n._(msg`Pause ${name}`)],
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
  connection: msg({ message: "connection", context: "a kind of resource, in a change's title" }),
  link: msg({ message: "link", context: "a kind of resource, in a change's title" }),
  certificate: msg({ message: "certificate", context: "a kind of resource, in a change's title" }),
  "registry login": msg({ message: "registry login", context: "a kind of resource, in a change's title" }),
  "backup destination": msg({ message: "backup destination", context: "a kind of resource, in a change's title" }),
  "backup policy": msg({ message: "backup policy", context: "a kind of resource, in a change's title" }),
  "catalog source": msg({ message: "catalog source", context: "a kind of resource, in a change's title" }),
  "firewall rule": msg({ message: "firewall rule", context: "a kind of resource, in a change's title" }),
  "firewall policy": msg({ message: "firewall policy", context: "a kind of resource, in a change's title" }),
  "signin provider": msg({ message: "sign-in provider", context: "a kind of resource, in a change's title" }),
  "gitlab connection": msg({ message: "GitLab connection", context: "a kind of resource, in a change's title" }),
  "github app": msg({ message: "GitHub App", context: "a kind of resource, in a change's title" }),
  "ssh config": msg({ message: "SSH settings", context: "a kind of resource, in a change's title" }),
};

const NOUN = new RegExp(
  `^(Add|Change|Remove|Delete) the (${Object.keys(NOUNS)
    .sort((a, b) => b.length - a.length)
    .join("|")}) ([A-Za-z0-9][\\w.-]*)$`,
);

/** The CLI's "Add the variable LOG_LEVEL", "Remove the alert rule high-cpu" (apicli's changeSummary). */
function nounTitle(summary: string, i18n: I18n): string | undefined {
  const m = NOUN.exec(summary);
  if (!m) return undefined;
  const [, verb = "", kind = "", name = ""] = m;
  const said = NOUNS[kind];
  if (!said) return undefined;
  const noun = i18n._(said);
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

/** The shortest, which take a name alone: tried last, so a longer template wins. */
const LAST: readonly [RegExp, Say][] = [
  [
    /^Add (.+?) to ([A-Za-z0-9][\w.-]*)$/,
    ([, name = "", project = ""], i18n) => i18n._(msg`Add ${name} to ${project}`),
  ],
  [/^Add ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Add ${name}`)],
  [/^Remove ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Remove ${name}`)],
  [/^Delete ([A-Za-z0-9][\w.-]*)$/, ([, name = ""], i18n) => i18n._(msg`Delete ${name}`)],
  [/^Move ([A-Za-z0-9][\w.-]*) to (.+?)$/, ([, name = "", to = ""], i18n) => i18n._(msg`Move ${name} to ${to}`)],
];

/**
 * A change's title in the reader's language, from the template that made it, or undefined where none did. An
 * undo's and a rollback's carry the title of what they undo, worded in turn.
 */
export function summaryInWords(summary: string, i18n: I18n): string | undefined {
  const undo = /^Undo: (.+)$/.exec(summary);
  if (undo) {
    const reverted = summaryInWords(undo[1] ?? "", i18n) ?? undo[1] ?? "";
    return i18n._(msg`Undo: ${reverted}`);
  }
  const back = /^Roll back (.+)$/.exec(summary);
  const inner = back ? summaryInWords(back[1] ?? "", i18n) : undefined;
  if (inner) return i18n._(msg`Roll back ${inner}`);
  for (const [pattern, say] of TEMPLATES) {
    const m = pattern.exec(summary);
    if (m) return say(m, i18n);
  }
  const noun = nounTitle(summary, i18n);
  if (noun) return noun;
  for (const [pattern, say] of LAST) {
    const m = pattern.exec(summary);
    if (m) return say(m, i18n);
  }
  return undefined;
}
