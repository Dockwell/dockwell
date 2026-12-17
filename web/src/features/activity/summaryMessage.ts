// SPDX-License-Identifier: AGPL-3.0-only

import { type ChangeSummary, ChangeSummaryKind as Kind } from "@dockwell/api";
import type { I18n } from "@lingui/core";
import { msg } from "@lingui/core/macro";

import { gitHookSummaryText, resourceActionText } from "./summaries";

/** Words an explicit summary in the reader's language. Unknown or incomplete messages use the stored text. */
export function summaryMessageText(message: ChangeSummary, fallback: string, i18n: I18n): string {
  const {
    account,
    operation,
    action,
    app,
    artifact,
    branch,
    commit,
    database,
    destination,
    domain,
    environment,
    from,
    image,
    kind,
    name,
    path,
    preview,
    project,
    reason,
    release,
    repository,
    revision,
    servers,
    server,
    service,
    source,
    target,
    to,
    verb,
    version,
  } = message.parts;
  switch (message.kind) {
    case Kind.BUILD_APP:
      return repository && name ? i18n._(msg`Build ${repository} as ${name}`) : fallback;
    case Kind.RUN_IMAGE: {
      const wanted = image;
      return wanted && name ? i18n._(msg`Run ${wanted} as ${name}`) : fallback;
    }
    case Kind.RUN_FOLDER:
      return name && path ? i18n._(msg`Run ${name} from ${path}`) : fallback;
    case Kind.INSTALL_APP:
      return app && version && project ? i18n._(msg`Install ${app} ${version} as ${project}`) : fallback;
    case Kind.ROUTE_DOMAIN: {
      const wanted = domain;
      const name = service;
      return wanted && name ? i18n._(msg`Send ${wanted} to ${name}`) : fallback;
    }
    case Kind.ROUTE_FOLLOWED_DOMAIN:
      return domain && service && app ? i18n._(msg`Send ${domain} to ${service}, and point ${app} at it`) : fallback;
    case Kind.REDIRECT_DOMAIN: {
      const wanted = domain;
      const goesTo = target;
      return wanted && goesTo ? i18n._(msg`Redirect ${wanted} to ${goesTo}`) : fallback;
    }
    case Kind.ADD_DNS_PROVIDER:
      return name ? i18n._(msg`Add the DNS provider ${name}`) : fallback;
    case Kind.RUN_COMPOSE: {
      const projectName = name;
      return projectName ? i18n._(msg`Run ${projectName} from a Compose file`) : fallback;
    }
    case Kind.RUN_COMPOSE_FILE:
      return i18n._(msg`Run a Compose file`);
    case Kind.DEPLOY_APP: {
      const wanted = artifact;
      return wanted && name ? i18n._(msg`Deploy ${wanted} to ${name}`) : fallback;
    }
    case Kind.RUN_SCHEDULED_TASK:
      return name ? i18n._(msg`Run ${name} on a schedule`) : fallback;
    case Kind.SETUP_DEFAULTS:
      return i18n._(msg`Set up the default project and environment`);
    case Kind.CHANGE_AUTOMATIC_UPDATES:
      return name ? i18n._(msg`Change automatic updates on ${name}`) : fallback;
    case Kind.REVERT_TO_REVISION:
      return name && revision ? i18n._(msg`Revert ${name} to revision ${revision}`) : fallback;
    case Kind.KEEP_OUTSIDE_CHANGES:
      return name ? i18n._(msg`Keep the changes made to ${name} outside Dockwell`) : fallback;
    case Kind.MOVE_APP:
      return name && destination ? i18n._(msg`Move ${name} to ${destination}`) : fallback;
    case Kind.ADD_CATALOG_COMPANION:
      return app && project ? i18n._(msg`Add ${app} to ${project}`) : fallback;
    case Kind.SETUP_ALERT_RULES:
      return i18n._(msg`Set up the default alert rules`);
    case Kind.GIT_HOOK:
      return verb ? (gitHookSummaryText(verb, name ?? "", i18n) ?? fallback) : fallback;
    case Kind.RESOURCE_ACTION:
      return verb && kind && name ? (resourceActionText(verb, kind, name, i18n) ?? fallback) : fallback;
    case Kind.UPDATE_COMPOSE:
      return name ? i18n._(msg`Update ${name} from a Compose file`) : fallback;
    case Kind.REMOVE_CATALOG_COMPANION:
      return app && project ? i18n._(msg`Remove ${app} from ${project}`) : fallback;
    case Kind.DRAIN:
      return name && project ? i18n._(msg`Send ${project} logs to ${name}`) : fallback;
    case Kind.ROTATE_SSH_KEY:
      if (!account || !servers) return fallback;
      switch (operation) {
        case "Add":
          return i18n._(msg`Add a key for ${account} on ${servers}`);
        case "Remove":
          return i18n._(msg`Remove a key for ${account} on ${servers}`);
        case "Replace":
          return i18n._(msg`Replace a key for ${account} on ${servers}`);
        default:
          return fallback;
      }
    case Kind.UPGRADE_DOCKER:
      if (servers && version === "the selected releases")
        return i18n._(msg`Upgrade Docker on ${servers} to the selected releases`);
      return servers && version ? i18n._(msg`Upgrade Docker on ${servers} to ${version}`) : fallback;
    case Kind.UPGRADE_CATALOG_VERSION:
      return project && from && version ? i18n._(msg`Upgrade ${project} from ${from} to ${version}`) : fallback;
    case Kind.UPGRADE_CATALOG_RELEASE:
      return project && release && app && version
        ? i18n._(msg`Upgrade ${project} to release ${release} of ${app}, the same ${version}`)
        : fallback;
    case Kind.AUTOMATIC_FAILOVER:
      return database && from && to ? i18n._(msg`Fail over ${database} from ${from} to ${to}`) : fallback;
    case Kind.DATABASE_FAILOVER_POLICY:
      if (!database) return fallback;
      if (action === "enable") return i18n._(msg`Turn on automatic failover for ${database}`);
      if (action === "disable") return i18n._(msg`Turn off automatic failover for ${database}`);
      if (action === "update") return i18n._(msg`Update automatic failover for ${database}`);
      return fallback;
    case Kind.FINISH_DATABASE_FAILOVER:
      return database ? i18n._(msg`Finish failover for ${database}`) : fallback;
    case Kind.REBUILD_DATABASE_REPLICA:
      return database && server ? i18n._(msg`Rebuild ${database} replica on ${server}`) : fallback;
    case Kind.OPEN_PREVIEW:
      return preview && branch && commit ? i18n._(msg`Open preview ${preview} for ${branch} at ${commit}`) : fallback;
    case Kind.REDEPLOY_PREVIEW:
      return preview && branch && commit
        ? i18n._(msg`Redeploy preview ${preview} for ${branch} at ${commit}`)
        : fallback;
    case Kind.CLOSE_PREVIEW:
      if (!preview) return fallback;
      return reason === "expired" ? i18n._(msg`Expire preview ${preview}`) : i18n._(msg`Close preview ${preview}`);
    case Kind.REMOVE_PREVIEW_SHARED_VALUES:
      return preview && source
        ? i18n._(msg`Remove shared values from preview ${preview} after ${source} became protected`)
        : fallback;
    case Kind.SHARE_PREVIEW_VALUE:
      if (!kind || !name || !environment) return fallback;
      return action === "unshare"
        ? i18n._(msg`Stop sharing ${kind} ${name} with previews on ${environment}`)
        : i18n._(msg`Share ${kind} ${name} with previews on ${environment}`);
    case Kind.UNDO:
    case Kind.ROLL_BACK: {
      const inner = message.inner && summaryMessageText(message.inner, "", i18n);
      if (!inner) return fallback;
      // Both templates share the legacy patterns' placeholder names.
      const reverted = inner;
      return i18n._(message.kind === Kind.UNDO ? msg`Undo: ${reverted}` : msg`Roll back ${inner}`);
    }
    default:
      return fallback;
  }
}
