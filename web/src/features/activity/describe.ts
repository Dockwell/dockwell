// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import {
  ActorKind,
  AlertRule_Condition,
  AlertRule_Severity,
  type Change,
  ChangeState,
  DrillResult,
  type Event,
  EventKind,
  GitHookOutcome,
  HealthState,
  IntentKind,
  ProviderAction,
  Role,
  StepState,
  Surface,
} from "@dockwell/api";
import type { IconName, Status } from "@dockwell/ui";
import type { I18n } from "@lingui/core";
import { msg, plural } from "@lingui/core/macro";
import { useLingui } from "@lingui/react/macro";
import { useMemo } from "react";

import { formatBytes, formatDateTime } from "../../lib/format";
import { useTimeWords } from "../../lib/time";
import { useRolePhrase } from "../auth/user";
import { useBackupName } from "../backups/useBackups";
import { failoverLossWords, failoverRetryWords } from "../databases/failoverLag";
import { providerDisplayName } from "../dns/dns";
import { localAccessName } from "./actor";
import { useKnownNames } from "./knownNames";
import { type KnownNames, NO_NAMES, summaryInWords } from "./summaries";
import { summaryMessageText } from "./summaryMessage";

/** How an event shows on the timeline. */
export interface Described {
  title: string;
  icon: IconName;
  /** Only for an outcome worth noticing; routine events stay neutral. */
  tone?: "warning" | "critical" | "cobalt";
}

/**
 * Says each event in the active locale: its title, mark and tone. A change
 * is named by its summary, as its author wrote it; an undo or rollback by
 * the summary of the change it reverts, once that is known.
 */
export function useDescribe(): (event: Event, summaries: ReadonlyMap<string, string>) => Described {
  const { t, i18n } = useLingui();
  const known = useKnownNames();
  const time = useTimeWords();
  const rolePhrase = useRolePhrase();
  const named = useBackupName();
  return useMemo(
    () => (event: Event, summaries: ReadonlyMap<string, string>) => {
      const change = event.change;
      if (event.kind === EventKind.CHANGE && change) return describeChange(change, summaries, i18n, known);
      const name = event.subject?.localAccess
        ? localAccessName(event.subject.name, event.subject.localAccess.scope, event.subject.localAccess.host, i18n)
        : (event.subject?.name ?? "");
      // What the drift timer found at Cloudflare is a health event with words of its own, below.
      if (event.kind === EventKind.HEALTH && !event.cloudflare) return describeHealth(event, i18n);
      if (event.kind === EventKind.PUSH) return describePush(event, i18n);
      if (event.kind === EventKind.ALERT) return describeAlert(event, i18n);
      if (event.action.startsWith("drain.")) {
        const name = event.drain?.name ?? event.subject?.name ?? "";
        if (event.action === "drain.recovered") return { title: t`${name} resumed sending records`, icon: "activity" };
        if (event.action === "drain.losing")
          return { title: t`Some records expired before ${name} could send them`, icon: "activity", tone: "warning" };
        return { title: t`${name} stopped sending records`, icon: "activity", tone: "critical" };
      }
      if (event.preview) {
        const name = event.preview.environmentName;
        if (event.action === "preview.slept") return { title: t`Preview ${name} went to sleep`, icon: "moon" };
        if (event.action === "preview.woke") return { title: t`Preview ${name} woke up`, icon: "sun" };
      }
      const copyPlace = event.controlBackup?.place;
      switch (event.action) {
        case "fleet.address_only_retired": {
          // Every ingress verified the app's fleet addresses, so none reaches it by its Docker address now (ADR 0129).
          const app = event.subject?.name;
          return {
            title: app
              ? t`${app} is now reached by its fleet addresses alone, from every server`
              : t`The app is now reached by its fleet addresses alone, from every server`,
            icon: "globe",
          };
        }
        case "service.first_start_retried": {
          const app = event.subject?.name;
          const retry = event.firstStartRetry;
          const attempt = retry?.attempt ?? 0;
          const server = retry?.serverName;
          let title: string;
          if (app && server && attempt > 0) {
            title = t`Restarted ${app} on ${server} after MongoDB's setup left its port busy (attempt ${attempt})`;
          } else if (app && attempt > 0) {
            title = t`Restarted ${app} after MongoDB's setup left its port busy (attempt ${attempt})`;
          } else if (app && server) {
            title = t`Restarted ${app} on ${server} after MongoDB's setup left its port busy`;
          } else if (app) {
            title = t`Restarted ${app} after MongoDB's setup left its port busy`;
          } else if (attempt > 0) {
            title = t`Restarted MongoDB after its setup left its port busy (attempt ${attempt})`;
          } else {
            title = t`Restarted MongoDB after its setup left its port busy`;
          }
          return { title, icon: "activity", tone: "warning" };
        }
        case "control_backup.requested":
          return { title: t`Requested a control plane backup`, icon: "archive" };
        case "control_backup.taken":
          return { title: t`Backed up the control plane`, icon: "archive" };
        case "control_backup.sent":
          return {
            title: copyPlace ? t`Sent a control plane backup to ${copyPlace}` : t`Sent a control plane backup`,
            icon: "archive",
          };
        case "control_backup.failed":
          return {
            title: copyPlace ? t`A control plane backup failed at ${copyPlace}` : t`A control plane backup failed`,
            icon: "archive",
            tone: "critical",
          };
        case "control_backup.destination":
          return { title: t`Changed the control plane backup destination`, icon: "archive" };
        case "control_backup.dismiss_destination":
          return { title: t`Dismissed an earlier control plane backup destination`, icon: "archive" };
        case "control_backup.servers":
          return { title: t`Changed which servers keep control plane copies`, icon: "archive" };
        case "control_backup.show_passphrase":
          return { title: t`Showed the recovery passphrase`, icon: "key" };
        case "control_backup.set_passphrase":
          return { title: t`Set the recovery passphrase`, icon: "key" };
        case "control_backup.confirm_passphrase":
          return { title: t`Confirmed the recovery passphrase was kept`, icon: "key" };
        case "control_move.started":
          return { title: t`Started moving the control plane to another machine`, icon: "server" };
        case "control_move.handing_over":
          return { title: t`Began handing the control plane over`, icon: "server" };
        case "control_move.moved":
          return { title: t`Moved the control plane to another machine`, icon: "server" };
        case "control_move.received":
          return { title: t`The control plane moved here`, icon: "server" };
        case "control_move.cancelled":
          return { title: t`A move of the control plane didn't go ahead`, icon: "server", tone: "warning" };
        case "control_move.confirmed":
          return { title: t`Confirmed the control plane's move`, icon: "server" };
        case "control_move.undone":
          return { title: t`Took the control plane back on the old control server`, icon: "server", tone: "warning" };
        case "control_move.superseded":
          return { title: t`A newer control plane leads, so this one stopped`, icon: "server", tone: "critical" };
        case "control_move.new_server_stopped":
          return { title: t`The new control server stopped leading after the undo`, icon: "server" };
        case "control_move.receiver_destroyed":
          return {
            title: t`Confirmed the receiving server's control data was destroyed`,
            icon: "server",
            tone: "warning",
          };
        case "database_failover.cancel":
          return {
            title: name ? t`Cancelled automatic failover for ${name}` : t`Cancelled automatic failover`,
            icon: "database",
            tone: "warning",
          };
      }
      // A backup by what it's of, then its volume, as the Backups page names it (#1206 audit's review, M2).
      const volume = named.label(named.of(event.subject?.scope ?? "", event.backup?.volume ?? name));
      if (event.action === "backup.taken") return { title: t`Backed up ${volume}`, icon: "archive" };
      if (event.action === "backup.failed") {
        return { title: t`The backup of ${volume} failed`, icon: "archive", tone: "critical" };
      }
      if (event.action === "backup.deleted") return { title: t`Deleted a backup of ${volume}`, icon: "archive" };
      if (event.action === "backup.download_started")
        return { title: t`Started downloading a backup of ${volume}`, icon: "download" };
      if (event.action === "backup.download_stopped")
        return { title: t`Download stopped for a backup of ${volume}`, icon: "download", tone: "warning" };
      if (event.action === "backup.downloaded") return { title: t`Downloaded a backup of ${volume}`, icon: "download" };
      // An app taken on as it is, its database password one of its own names, by the
      // person who chose that (ADR 0096). It names the app, and never the password.
      if (event.action === "service.take_on_guessable_password") {
        return {
          title: name
            ? t`Chose to take on ${name} with a password or key anyone can guess`
            : t`Chose to take on an app with a password or key anyone can guess`,
          icon: "key",
          tone: "warning",
        };
      }
      // An app opened through the panel, on an origin of its own (ADR 0061).
      if (event.action === "service.open") {
        return {
          title: name ? t`Opened ${name} through the panel` : t`Opened an app through the panel`,
          icon: "external",
        };
      }
      const destination = event.backup?.destination ?? "";
      if (event.action === "backup.copy_failed") {
        return { title: t`The backup of ${volume} didn't reach ${destination}`, icon: "archive", tone: "critical" };
      }
      if (event.action === "backup.fetched") {
        return { title: t`Fetched a backup of ${volume} from ${destination}`, icon: "archive" };
      }
      if (event.action === "backup.fetch_failed") {
        return {
          title: t`A backup of ${volume} couldn't be fetched from ${destination}`,
          icon: "archive",
          tone: "critical",
        };
      }
      if (event.action === "backup.server_copy_removed") {
        return {
          title: t`Removed a backup of ${volume} from its server, and kept it on ${destination}`,
          icon: "archive",
        };
      }
      if (event.action === "backup.copy_kept") {
        return { title: t`${destination} kept a backup of ${volume} that was to go`, icon: "archive", tone: "warning" };
      }
      if (event.action === "backup.drill") {
        switch (event.backup?.drill) {
          case DrillResult.PASSED:
            return { title: t`Checked that a backup of ${volume} restores`, icon: "archive" };
          case DrillResult.FAILED:
            return { title: t`A backup of ${volume} didn't restore in its check`, icon: "archive", tone: "critical" };
        }
        return { title: t`A backup of ${volume} wasn't checked`, icon: "archive", tone: "warning" };
      }
      // What became of making a catalog app's owner (ADR 0105): who, and what the app
      // said where it failed, scrubbed.
      if (event.action.startsWith("app_owner.")) {
        const owned = event.appOwner;
        const app = owned?.app || t`an app`;
        const who = owned?.email || owned?.user || "";
        switch (event.action) {
          case "app_owner.made":
            return { title: who ? t`Made ${app}'s owner, ${who}` : t`Made ${app}'s owner`, icon: "user" };
          case "app_owner.failed":
            return {
              title: owned?.error ? t`Couldn't make ${app}'s owner: ${owned.error}` : t`Couldn't make ${app}'s owner`,
              icon: "user",
              tone: "critical",
            };
          case "app_owner.opened":
            return { title: t`${app} opened to everyone before its owner was made`, icon: "user", tone: "warning" };
          case "app_owner.unset_failed":
            return {
              title: owned?.error
                ? t`Couldn't take out what only making ${app}'s owner needed: ${owned.error}`
                : t`Couldn't take out what only making ${app}'s owner needed`,
              icon: "user",
              tone: "warning",
            };
        }
      }
      const task = event.taskRun?.displayName || event.taskRun?.task || name;
      const server = name || event.subject?.id || t`a server`;
      const resourceName = event.reconciled?.name ?? "";
      switch (event.action) {
        case "task.failed":
          return {
            title: task ? t`${task} failed` : t`A scheduled task failed`,
            icon: "clock",
            tone: "critical",
          };
        case "task.recovered":
          return {
            title: task ? t`${task} succeeded after a failure` : t`A scheduled task succeeded after a failure`,
            icon: "clock",
            tone: "cobalt",
          };
        case "task.run":
          return { title: task ? t`Asked to run ${task}` : t`Asked to run a scheduled task`, icon: "clock" };
        case "ci_status.failed":
          return {
            title: name ? t`Couldn't report deploy status for ${name}` : t`Couldn't report deploy status`,
            icon: "commit",
            tone: "warning",
          };
        case "ci_status.retried":
          return {
            title: name ? t`Retried reporting deploy status for ${name}` : t`Retried reporting deploy status`,
            icon: "commit",
          };
        case "server.join":
          return event.actor?.kind === ActorKind.DOCKWELL
            ? { title: t`${server} joined as the control server`, icon: "server" }
            : { title: t`${server} joined the fleet`, icon: "server" };
        case "server.down":
          // Its agent was away for a minute; the event says when it went quiet (#1049).
          return { title: t`${server} went down`, icon: "server", tone: "critical" };
        case "server.back": {
          const down = event.outage?.downTime;
          const back = event.outage?.backTime;
          const span = down && back ? time.span(timestampDate(back).getTime() - timestampDate(down).getTime()) : "";
          return { title: span ? t`${server} is back, after ${span} down` : t`${server} is back`, icon: "server" };
        }
        case "server.renew":
          return { title: t`${server} renewed its certificate`, icon: "server" };
        case "server.certificate_taken":
          return { title: t`Took the certificate ${server} renewed with the other control server`, icon: "server" };
        case "server.revoke":
          return { title: t`Removed ${server} from the fleet`, icon: "server", tone: "warning" };
        case "server.rename": {
          // The names it had and has, as they were then: the subject reads as it's named now (ADR 0128).
          const was = event.setting?.previous ?? "";
          const now = event.setting?.value ?? server;
          return { title: was ? t`Renamed ${was} to ${now}` : t`Renamed ${server}`, icon: "server" };
        }
        case "server.public_address": {
          const address = event.publicAddress?.address ?? "";
          const previous = event.publicAddress?.previous ?? "";
          return {
            title: previous
              ? t`Set the public address of ${server} to ${address}, which was ${previous}`
              : t`Set the public address of ${server} to ${address}`,
            icon: "server",
          };
        }
        case "server.reconciled_made":
          return {
            title: t`${server} made ${resourceName} again while the control plane was away`,
            icon: "server",
          };
        case "server.reconciled_started":
          return {
            title: t`${server} started ${resourceName} again on its own`,
            icon: "server",
          };
        case "server.reconciled_paused":
          return {
            title: t`${server} restored the pause on ${resourceName}`,
            icon: "pause",
          };
        case "server.reconciled_waiting":
          return {
            // With no resource, it's the whole server's, as when Docker doesn't answer.
            title: resourceName
              ? t`${server} left ${resourceName} as it is, and says why`
              : t`${server} couldn't see or put back what it should run`,
            icon: "server",
            tone: "warning",
          };
        case "server.reconciled_dropped": {
          const count = event.reconciled?.dropped ?? 0;
          return {
            title: plural(count, {
              one: `${server} dropped # entry of what it did while the control plane was away, as it keeps 500`,
              other: `${server} dropped # entries of what it did while the control plane was away, as it keeps 500`,
            }),
            icon: "server",
            tone: "warning",
          };
        }
        case "server.desired_sent": {
          // What the server's agent keeps, so the server can be put back while the
          // control plane is away (ADR 0054). A new cache is worth a look: it can be
          // a reinstall, or another holder of the server's identity.
          const sent = event.desiredSent;
          const count = sent?.withValues ?? 0;
          return sent?.newCache
            ? {
                title: plural(count, {
                  one: `${server}'s agent has a new cache, and was sent the variables and secrets of # resource it runs`,
                  other: `${server}'s agent has a new cache, and was sent the variables and secrets of # resources it runs`,
                }),
                icon: "server",
                tone: "warning",
              }
            : sent?.firstCache
              ? {
                  title: plural(count, {
                    one: `Sent ${server}'s agent, which kept none before, the variables and secrets of # resource it runs`,
                    other: `Sent ${server}'s agent, which kept none before, the variables and secrets of # resources it runs`,
                  }),
                  icon: "server",
                }
              : {
                  title: plural(count, {
                    one: `Sent ${server}'s agent the variables and secrets of # resource it runs, to keep while the control plane is away`,
                    other: `Sent ${server}'s agent the variables and secrets of # resources it runs, to keep while the control plane is away`,
                  }),
                  icon: "server",
                };
        }
        case "server.desired_unknown": {
          // What the agent keeps that the store doesn't know, at that revision, is
          // left as it is: only a restored or rebuilt store holds less (ADR 0054).
          const count = event.desiredSent?.unknown ?? 0;
          return {
            title: plural(count, {
              one: `${server}'s agent keeps # resource this control plane has no record of at that revision, and it was left as it is`,
              other: `${server}'s agent keeps # resources this control plane has no record of at that revision, and they were left as they are`,
            }),
            icon: "server",
            tone: "warning",
          };
        }
        case "server.public_address_clear": {
          const previous = event.publicAddress?.previous ?? "";
          return { title: t`Cleared the public address of ${server}, which was ${previous}`, icon: "server" };
        }
        case "terminal.open": {
          const as = event.terminal?.title ?? "";
          const container = event.terminal?.container ?? "";
          if (container) return { title: t`Opened a shell in ${container} on ${server}`, icon: "terminal" };
          return {
            title: as ? t`Opened a terminal on ${server}, as ${as}` : t`Opened a terminal on ${server}`,
            icon: "terminal",
          };
        }
        case "terminal.close": {
          const opened = event.terminal?.openTime;
          const ended = event.terminal?.end?.time;
          const container = event.terminal?.container ?? "";
          const open =
            opened && ended ? time.span(timestampDate(ended).getTime() - timestampDate(opened).getTime()) : "";
          if (container) {
            return {
              title: open
                ? t`Closed a shell in ${container} on ${server}, open ${open}`
                : t`Closed a shell in ${container} on ${server}`,
              icon: "terminal",
            };
          }
          return {
            title: open ? t`Closed a terminal on ${server}, open ${open}` : t`Closed a terminal on ${server}`,
            icon: "terminal",
          };
        }
        case "terminal.invite": {
          const member = event.terminal?.participant?.name || event.terminal?.participant?.id || "";
          return { title: t`Invited ${member} to a terminal on ${server}`, icon: "terminal" };
        }
        case "terminal.accept":
          return { title: t`Accepted a terminal invitation on ${server}`, icon: "terminal" };
        case "terminal.control": {
          switch (event.terminal?.shareReason) {
            case "took back":
              return { title: t`Took back control of a terminal on ${server}`, icon: "terminal" };
            case "participant access ended":
            case "owner reconnected":
              return { title: t`Returned control of a terminal on ${server} to its owner`, icon: "terminal" };
          }
          const member = event.terminal?.participant?.name || event.terminal?.participant?.id || "";
          return { title: t`Gave ${member} control of a terminal on ${server}`, icon: "terminal" };
        }
        case "terminal.revoke": {
          const member = event.terminal?.participant?.name || event.terminal?.participant?.id || "";
          switch (event.terminal?.shareReason) {
            case "invitation expired":
              return { title: t`${member}'s terminal invitation on ${server} expired`, icon: "terminal" };
            case "invitation revoked":
              return { title: t`Revoked ${member}'s terminal invitation on ${server}`, icon: "terminal" };
            case "invitation declined":
              return { title: t`Declined a terminal invitation on ${server}`, icon: "terminal" };
            case "left":
              return { title: t`Left a shared terminal on ${server}`, icon: "terminal" };
            case "session ended":
              return { title: t`${member}'s terminal access on ${server} ended with their sign-in`, icon: "terminal" };
            default:
              return { title: t`Ended ${member}'s terminal access on ${server}`, icon: "terminal" };
          }
        }
        case "terminal.open_failed": {
          const container = event.terminal?.container ?? "";
          return {
            title: container
              ? t`Couldn't open a shell in ${container} on ${server}`
              : t`Couldn't open a terminal on ${server}`,
            icon: "terminal",
            tone: "warning",
          };
        }
        case "terminal.open_unconfirmed": {
          // A root shell asked for, with no passkey following: what a stolen session looks like.
          const container = event.terminal?.container ?? "";
          return {
            title: container
              ? t`Asked for a passkey to open a shell in ${container} on ${server}, and none came`
              : t`Asked for a passkey to open a terminal on ${server}, and none came`,
            icon: "terminal",
            tone: "warning",
          };
        }
        case "file.read": {
          const path = event.subject?.path ?? "";
          return { title: t`Read ${path} on ${server}`, icon: "file" };
        }
        case "file.refuse": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't open ${path} on ${server}`, icon: "file", tone: "warning" };
        }
        case "file.save": {
          const path = event.subject?.path ?? "";
          return { title: t`Saved ${path} on ${server}`, icon: "file" };
        }
        case "file.save_way_back_in": {
          // Passkey or not, this is what a stolen session would do: worth a look.
          const path = event.subject?.path ?? "";
          return { title: t`Saved ${path} on ${server}, which can let someone back in`, icon: "file", tone: "warning" };
        }
        case "file.save_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Asked for a passkey to save ${path} on ${server}, and none came`,
            icon: "file",
            tone: "warning",
          };
        }
        case "file.save_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't save ${path} on ${server}`, icon: "file", tone: "warning" };
        }
        case "file.save_unknown": {
          const path = event.subject?.path ?? "";
          return { title: t`May have saved ${path} on ${server}`, icon: "file", tone: "warning" };
        }
        // Who, as what, where (ADR 0049).
        case "member.invite": {
          const m = event.member;
          return {
            title: t`Invited ${m?.email ?? ""} as ${rolePhrase(m?.role ?? Role.UNSPECIFIED, { projectId: m?.projectId ?? "", projectName: m?.projectName ?? "" })}`,
            icon: "users",
          };
        }
        case "member.invite_revoke":
          return { title: t`Revoked the invite for ${event.member?.email ?? ""}`, icon: "users" };
        case "member.join": {
          const m = event.member;
          const who = m?.name || m?.email || "";
          const as = rolePhrase(m?.role ?? Role.UNSPECIFIED, {
            projectId: m?.projectId ?? "",
            projectName: m?.projectName ?? "",
          });
          // The address they joined from, which is how a join nobody expected is noticed (ADR 0049).
          const from = m?.address ?? "";
          return { title: from ? t`${who} joined as ${as}, from ${from}` : t`${who} joined as ${as}`, icon: "users" };
        }
        case "member.role": {
          const m = event.member;
          const who = m?.name || m?.email || "";
          const where = { projectId: m?.projectId ?? "", projectName: m?.projectName ?? "" };
          const role = m?.role ?? Role.UNSPECIFIED;
          const was = m?.previousRole ?? Role.UNSPECIFIED;
          const before = rolePhrase(was, where);
          // What a lowering ended goes with it, as that's what whoever reads this wants to know,
          // each as one whole sentence, so a translation can put it where its language does.
          const signedOut = (m?.sessions ?? 0) + (m?.tokens ?? 0) > 0;
          const invites = (m?.invites ?? 0) > 0;
          if (role === Role.UNSPECIFIED) {
            const title =
              signedOut && invites
                ? t`Took back ${who}'s role as ${before}, which signed them out and revoked their tokens and invites`
                : signedOut
                  ? t`Took back ${who}'s role as ${before}, which signed them out and revoked their tokens`
                  : invites
                    ? t`Took back ${who}'s role as ${before}, which revoked their invites`
                    : t`Took back ${who}'s role as ${before}`;
            return { title, icon: "users" };
          }
          const now = rolePhrase(role, where);
          if (was === Role.UNSPECIFIED) return { title: t`Made ${who} ${now}`, icon: "users" };
          const title =
            signedOut && invites
              ? t`Made ${who} ${now}, from ${before}, which signed them out and revoked their tokens and invites`
              : signedOut
                ? t`Made ${who} ${now}, from ${before}, which signed them out and revoked their tokens`
                : invites
                  ? t`Made ${who} ${now}, from ${before}, which revoked their invites`
                  : t`Made ${who} ${now}, from ${before}`;
          return { title, icon: "users" };
        }
        case "member.remove": {
          const m = event.member;
          const who = m?.name || m?.email || "";
          const changes = m?.changes ?? 0;
          // Their accounts at sign-in providers went too, where they had any (ADR 0095).
          const links = (m?.links ?? 0) > 0;
          const title =
            changes > 0 && links
              ? t`Removed ${who}, with their sessions, tokens, invites and provider accounts, and ${plural(changes, { one: "# change they'd planned", other: "# changes they'd planned" })}`
              : changes > 0
                ? t`Removed ${who}, with their sessions, tokens and invites, and ${plural(changes, { one: "# change they'd planned", other: "# changes they'd planned" })}`
                : links
                  ? t`Removed ${who}, with their sessions, tokens, invites and provider accounts`
                  : t`Removed ${who}, with their sessions, tokens and invites`;
          return { title, icon: "users", tone: "warning" };
        }
        case "member.protections_confirm":
          return { title: t`Confirmed which environments are protected`, icon: "shield" };
        case "owner.transfer": {
          const who = event.subject?.name ?? "";
          return { title: who ? t`Made ${who} the owner` : t`Moved ownership of this install`, icon: "users" };
        }
        // Someone's own name or email, which only admins see: what it was, as a copy of
        // someone else's would read as them by its new one alone (#801's review, M1).
        case "account.name": {
          const value = event.setting?.value ?? "";
          const previous = event.setting?.previous ?? "";
          return {
            title: value && previous ? t`Changed their name from ${previous} to ${value}` : t`Changed their name`,
            icon: "user",
          };
        }
        case "account.email": {
          const value = event.setting?.value ?? "";
          const previous = event.setting?.previous ?? "";
          return {
            title: value && previous ? t`Changed their email from ${previous} to ${value}` : t`Changed their email`,
            icon: "user",
          };
        }
        case "account.time_zone": {
          const value = event.setting?.value ?? "";
          const previous = event.setting?.previous ?? "";
          if (!value) {
            return {
              title: previous
                ? t`Cleared their time zone, which was ${previous}`
                : t`Set their time zone to their browser's`,
              icon: "user",
            };
          }
          return {
            title: previous
              ? t`Changed their time zone from ${previous} to ${value}`
              : t`Set their time zone to ${value}`,
            icon: "user",
          };
        }
        // Each says what it replaced, as that's the way back to it.
        case "settings.name": {
          const value = event.setting?.value ?? "";
          const previous = event.setting?.previous ?? "";
          if (!value) return { title: t`Cleared this install's name, which was ${previous}`, icon: "settings" };
          return previous
            ? { title: t`Named this install ${value}, which was ${previous}`, icon: "settings" }
            : { title: t`Named this install ${value}`, icon: "settings" };
        }
        case "settings.panel_domain": {
          const value = event.setting?.value ?? "";
          const previous = event.setting?.previous ?? "";
          if (!value) {
            return previous
              ? { title: t`Stopped serving the panel on ${previous}`, icon: "settings" }
              : { title: t`Cleared the panel's domain`, icon: "settings" };
          }
          // The same domain, served another way: a tunnel or proxy that ends TLS, or Dockwell (ADR 0063).
          if (previous === value) {
            return event.setting?.behindProxy
              ? { title: t`Served the panel on ${value} behind a tunnel or proxy`, icon: "settings" }
              : { title: t`Served the panel on ${value} with its own certificate`, icon: "settings" };
          }
          if (event.setting?.behindProxy) {
            return { title: t`Set the panel's domain to ${value}, behind a tunnel or proxy`, icon: "settings" };
          }
          return previous
            ? { title: t`Set the panel's domain to ${value}, which was ${previous}`, icon: "settings" }
            : { title: t`Set the panel's domain to ${value}`, icon: "settings" };
        }
        case "settings.time_zone": {
          const value = event.setting?.value ?? "";
          const previous = event.setting?.previous ?? "";
          if (!value) {
            return {
              title: t`Cleared the time zone for new schedules, which was ${previous}, so they start in UTC`,
              icon: "settings",
            };
          }
          return previous
            ? { title: t`Set the time zone for new schedules to ${value}, which was ${previous}`, icon: "settings" }
            : { title: t`Set the time zone for new schedules to ${value}`, icon: "settings" };
        }
        // What new apps' automatic updates start as (ADR 0080).
        case "settings.auto_update":
          switch (event.setting?.value) {
            case "patch":
              return { title: t`Set new apps to take patch updates on their own`, icon: "settings" };
            case "minor":
              return { title: t`Set new apps to take minor and patch updates on their own`, icon: "settings" };
            case "any":
              return { title: t`Set new apps to take any update on their own`, icon: "settings" };
            default:
              return { title: t`Set new apps to wait for a person for each update`, icon: "settings" };
          }
        // The least anyone may choose for how often a passkey is asked for (ADR 0075).
        case "settings.step_up_floor":
          switch (event.setting?.value) {
            case "each_time":
              return { title: t`Set everyone to be asked for their passkey each time`, icon: "settings" };
            case "hourly":
              return { title: t`Set everyone to be asked for their passkey at least once an hour`, icon: "settings" };
            default:
              return { title: t`Let everyone choose how often their passkey is asked for`, icon: "settings" };
          }
        case "terminal_command.save": {
          const name = event.setting?.value ?? event.subject?.name ?? "";
          const previous = event.setting?.previous ?? "";
          if (previous && previous !== name) {
            return { title: t`Updated shared terminal command ${name}, which was ${previous}`, icon: "terminal" };
          }
          if (previous) {
            return { title: t`Updated shared terminal command ${name}`, icon: "terminal" };
          }
          return { title: t`Saved shared terminal command ${name}`, icon: "terminal" };
        }
        case "terminal_command.delete": {
          const name = event.setting?.value ?? event.subject?.name ?? "";
          return { title: t`Deleted shared terminal command ${name}`, icon: "terminal" };
        }
        case "ssh.key_add":
          return { title: t`Added an SSH key on ${server}`, icon: "lock" };
        case "ssh.key_remove":
          return { title: t`Removed an SSH key on ${server}`, icon: "lock" };
        case "ssh.disconnect":
          return { title: t`Disconnected an SSH session on ${server}`, icon: "lock" };
        case "ssh.unconfirmed":
          return { title: t`SSH operation unconfirmed on ${server}`, icon: "lock" };
        case "ssh.ban":
          return { title: t`Banned an SSH address on ${server}`, icon: "lock" };
        case "jail.ban":
          return { title: t`Banned a Fail2ban address on ${server}`, icon: "lock" };
        case "jail.unban":
          return { title: t`Unbanned a Fail2ban address on ${server}`, icon: "lock" };
        case "jail.unconfirmed": {
          const ban = event.fail2ban;
          const title =
            ban?.operation === "ban"
              ? t`Fail2ban ban of ${ban.address} in ${ban.jail} unconfirmed on ${server}`
              : ban?.operation === "unban"
                ? t`Fail2ban unban of ${ban.address} in ${ban.jail} unconfirmed on ${server}`
                : t`Fail2ban operation unconfirmed on ${server}`;
          return { title, icon: "lock" };
        }
        case "process.end": {
          const what = event.process?.name ?? "";
          const pid = event.process?.pid ?? 0;
          return event.process?.killed
            ? {
                title: t`Killed ${what} (PID ${pid}) on ${server}, as it didn't stop within 10 s`,
                icon: "stop",
                tone: "warning",
              }
            : { title: t`Stopped ${what} (PID ${pid}) on ${server}`, icon: "stop" };
        }
        case "process.end_failed": {
          const pid = event.process?.pid ?? 0;
          return { title: t`Couldn't stop PID ${pid} on ${server}`, icon: "stop", tone: "warning" };
        }
        case "process.end_unconfirmed": {
          const pid = event.process?.pid ?? 0;
          return {
            title: t`Asked for a passkey to stop PID ${pid} on ${server}, and none came`,
            icon: "key",
            tone: "warning",
          };
        }
        // What a person makes, moves, deletes and puts back (ADR 0045). What can let
        // someone back in reads as a warning, passkey or not, as a stolen session would do it.
        case "file.make": {
          const path = event.subject?.path ?? "";
          return event.subject?.wayBackIn
            ? { title: t`Made ${path} on ${server}, which can let someone back in`, icon: "file", tone: "warning" }
            : { title: t`Made ${path} on ${server}`, icon: "file" };
        }
        case "file.move": {
          const path = event.subject?.path ?? "";
          const to = event.subject?.toPath ?? "";
          return event.subject?.wayBackIn
            ? {
                title: t`Moved ${path} to ${to} on ${server}, which can let someone back in`,
                icon: "file",
                tone: "warning",
              }
            : { title: t`Moved ${path} to ${to} on ${server}`, icon: "file" };
        }
        case "file.delete": {
          const path = event.subject?.path ?? "";
          if (event.subject?.wayBackIn) {
            return {
              title: t`Deleted ${path} on ${server}, which can let someone back in`,
              icon: "trash",
              tone: "warning",
            };
          }
          return event.subject?.forGood
            ? { title: t`Deleted ${path} on ${server} for good`, icon: "trash" }
            : { title: t`Deleted ${path} on ${server}`, icon: "trash" };
        }
        case "file.restore": {
          const path = event.subject?.path ?? "";
          return event.subject?.wayBackIn
            ? { title: t`Put back ${path} on ${server}, which can let someone back in`, icon: "undo", tone: "warning" }
            : { title: t`Put back ${path} on ${server}`, icon: "undo" };
        }
        case "file.make_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't make ${path} on ${server}`, icon: "file", tone: "warning" };
        }
        case "file.move_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't move ${path} on ${server}`, icon: "file", tone: "warning" };
        }
        case "file.delete_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't delete ${path} on ${server}`, icon: "trash", tone: "warning" };
        }
        case "file.restore_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't put back ${path} on ${server}`, icon: "undo", tone: "warning" };
        }
        case "file.make_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Asked for a passkey to make ${path} on ${server}, and none came`,
            icon: "file",
            tone: "warning",
          };
        }
        case "file.move_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Asked for a passkey to move ${path} on ${server}, and none came`,
            icon: "file",
            tone: "warning",
          };
        }
        case "file.delete_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Asked for a passkey to delete ${path} on ${server}, and none came`,
            icon: "trash",
            tone: "warning",
          };
        }
        case "file.restore_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Asked for a passkey to put back ${path} on ${server}, and none came`,
            icon: "undo",
            tone: "warning",
          };
        }
        // An upload is a make with what's in it, and says as much (ADR 0045).
        case "file.upload": {
          const path = event.subject?.path ?? "";
          const size = formatBytes(event.subject?.sizeBytes ?? 0n, i18n.locale);
          const to = event.subject?.toPath ?? "";
          if (event.subject?.wayBackIn) {
            return {
              title: t`Uploaded ${path} to ${server}, which can let someone back in`,
              icon: "upload",
              tone: "warning",
            };
          }
          return to
            ? { title: t`Uploaded ${path} to ${server}, ${size}, and unpacked it into ${to}`, icon: "upload" }
            : { title: t`Uploaded ${path} to ${server}, ${size}`, icon: "upload" };
        }
        case "file.upload_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't upload ${path} to ${server}`, icon: "upload", tone: "warning" };
        }
        case "file.upload_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Asked for a passkey to upload ${path} to ${server}, and none came`,
            icon: "upload",
            tone: "warning",
          };
        }
        case "file.download": {
          // A folder or multi-item zip is made as it's sent, so its size isn't always known first.
          const path = event.subject?.path ?? "";
          const pathCount = event.subject?.pathCount || event.subject?.paths.length || 0;
          const bytes = event.subject?.sizeBytes ?? 0n;
          const size = formatBytes(bytes, i18n.locale);
          if (pathCount > 1) {
            return bytes > 0n
              ? {
                  title: plural(pathCount, {
                    one: `Downloaded # item from ${server}, ${size}`,
                    other: `Downloaded # items from ${server}, ${size}`,
                  }),
                  icon: "download",
                }
              : {
                  title: plural(pathCount, {
                    one: `Downloaded # item from ${server}`,
                    other: `Downloaded # items from ${server}`,
                  }),
                  icon: "download",
                };
          }
          return bytes > 0n
            ? { title: t`Downloaded ${path} from ${server}, ${size}`, icon: "download" }
            : { title: t`Downloaded ${path} from ${server}`, icon: "download" };
        }
        case "file.compress_started": {
          const path = event.subject?.path ?? "";
          const pathCount = event.subject?.pathCount || event.subject?.paths.length || 0;
          if (event.subject?.wayBackIn) {
            return {
              title: t`Started compressing ${path} on ${server}, which can let someone back in`,
              icon: "archive",
              tone: "warning",
            };
          }
          if (pathCount > 1) {
            return {
              title: plural(pathCount, {
                one: `Started compressing # item into ${path} on ${server}`,
                other: `Started compressing # items into ${path} on ${server}`,
              }),
              icon: "archive",
            };
          }
          return { title: t`Started compressing ${path} on ${server}`, icon: "archive" };
        }
        case "file.compress": {
          const path = event.subject?.path ?? "";
          const pathCount = event.subject?.pathCount || event.subject?.paths.length || 0;
          const size = formatBytes(event.subject?.sizeBytes ?? 0n, i18n.locale);
          if (event.subject?.wayBackIn) {
            return {
              title: t`Compressed ${path} on ${server}, which can let someone back in`,
              icon: "archive",
              tone: "warning",
            };
          }
          if (pathCount > 1) {
            return {
              title: plural(pathCount, {
                one: `Compressed # item into ${path} on ${server}, ${size}`,
                other: `Compressed # items into ${path} on ${server}, ${size}`,
              }),
              icon: "archive",
            };
          }
          return { title: t`Compressed ${path} on ${server}, ${size}`, icon: "archive" };
        }
        case "file.compress_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't compress ${path} on ${server}`, icon: "archive", tone: "warning" };
        }
        case "file.compress_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Asked for a passkey to compress ${path} on ${server}, and none came`,
            icon: "archive",
            tone: "warning",
          };
        }
        case "file.extract_started": {
          const path = event.subject?.path ?? "";
          const to = event.subject?.toPath ?? "";
          if (event.subject?.wayBackIn) {
            return {
              title: to
                ? t`Started extracting ${path} into ${to} on ${server}, which can let someone back in`
                : t`Started extracting ${path} on ${server}, which can let someone back in`,
              icon: "archive",
              tone: "warning",
            };
          }
          return {
            title: to
              ? t`Started extracting ${path} into ${to} on ${server}`
              : t`Started extracting ${path} on ${server}`,
            icon: "archive",
          };
        }
        case "file.extract": {
          const path = event.subject?.path ?? "";
          const to = event.subject?.toPath ?? "";
          return event.subject?.wayBackIn
            ? {
                title: t`Extracted ${path} into ${to} on ${server}, which can let someone back in`,
                icon: "archive",
                tone: "warning",
              }
            : { title: t`Extracted ${path} into ${to} on ${server}`, icon: "archive" };
        }
        case "file.extract_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't extract ${path} on ${server}`, icon: "archive", tone: "warning" };
        }
        case "file.extract_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Asked for a passkey to extract ${path} on ${server}, and none came`,
            icon: "archive",
            tone: "warning",
          };
        }
        case "file.access": {
          const path = event.subject?.path ?? "";
          const title = t`Changed permissions or ownership on ${path} on ${server}`;
          return event.subject?.wayBackIn ? { title, icon: "lock", tone: "warning" } : { title, icon: "lock" };
        }
        case "file.access_failed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`Couldn't change permissions or ownership on ${path} on ${server}`,
            icon: "lock",
            tone: "warning",
          };
        }
        case "file.access_unconfirmed": {
          const path = event.subject?.path ?? "";
          return {
            title: t`No passkey confirmed changing permissions or ownership on ${path} on ${server}`,
            icon: "lock",
            tone: "warning",
          };
        }
        case "file.fetch_started":
        case "file.fetch": {
          const path = event.subject?.path ?? "";
          const title =
            event.action === "file.fetch"
              ? t`Downloaded ${path} to ${server}`
              : t`Started downloading ${path} to ${server}`;
          return event.subject?.wayBackIn ? { title, icon: "download", tone: "warning" } : { title, icon: "download" };
        }
        case "file.fetch_failed": {
          const path = event.subject?.path ?? "";
          return { title: t`Couldn't download ${path} to ${server}`, icon: "download", tone: "warning" };
        }
        case "file.fetch_unconfirmed": {
          const path = event.subject?.path ?? "";
          return { title: t`No passkey confirmed downloading ${path} to ${server}`, icon: "download", tone: "warning" };
        }
        case "file.fetch_cancelled": {
          const path = event.subject?.path ?? "";
          return { title: t`Cancelled download of ${path} to ${server}`, icon: "download" };
        }
        case "file.change_unknown": {
          const path = event.subject?.path ?? "";
          return { title: t`May have changed ${path} on ${server}`, icon: "file", tone: "warning" };
        }
        case "change.apply_unconfirmed": {
          const summary = summaries.get(event.subject?.id ?? "");
          return {
            title: summary ? t`No passkey confirmed the plan “${summary}”` : t`No passkey confirmed the plan`,
            icon: "key",
            tone: "warning",
          };
        }
        case "owner.claim":
          return { title: t`Claimed this install`, icon: "key" };
        case "auth.sign_in":
          return { title: t`Signed in`, icon: "user" };
        case "session.revoke":
          return { title: t`Signed out other sessions`, icon: "logout" };
        case "passkey.add":
          return { title: name ? t`Added the passkey ${name}` : t`Added a passkey`, icon: "key" };
        case "passkey.add_with_recovery_code":
          // A recovery code stood in for the passkey: worth a look, as
          // whoever holds a code can do it.
          return {
            title: name
              ? t`Added the passkey ${name} after signing in with a recovery code`
              : t`Added a passkey after signing in with a recovery code`,
            icon: "key",
            tone: "warning",
          };
        case "passkey.add_with_authenticator_code":
          // As after a recovery code: a code stood in for the passkey.
          return {
            title: name
              ? t`Added the passkey ${name} after signing in with an authenticator code`
              : t`Added a passkey after signing in with an authenticator code`,
            icon: "key",
            tone: "warning",
          };
        case "passkey.remove":
          return { title: name ? t`Removed the passkey ${name}` : t`Removed a passkey`, icon: "key" };
        case "provider_link.create":
          return { title: t`Linked an account at a sign-in provider`, icon: "link" };
        case "provider_link.delete":
          return { title: t`Unlinked an account at a sign-in provider`, icon: "link" };
        case "auth.sessions_ended":
          // A provider stopped signing people in to Dockwell, so what it began ended (ADR 0095).
          return { title: t`Ended the sessions of a sign-in provider that stopped`, icon: "logout", tone: "warning" };
        case "totp.enable":
          return { title: t`Turned on codes from an authenticator app`, icon: "lock" };
        case "totp.disable":
          return { title: t`Turned off codes from an authenticator app`, icon: "lock" };
        case "totp.setup_discarded":
          // Wrong codes for a setup someone began, which may not be yours.
          return { title: t`Ended an authenticator app's setup after 5 wrong codes`, icon: "lock", tone: "warning" };
        case "totp.unlock":
          return {
            title: name ? t`Unlocked codes for ${name}` : t`Unlocked codes from an authenticator app`,
            icon: "lock",
          };
        case "recovery_codes.regenerate":
          return { title: t`Made new recovery codes`, icon: "lock" };
        case "token.create":
          return { title: name ? t`Created the API token ${name}` : t`Created an API token`, icon: "key" };
        case "token.revoke":
          return { title: name ? t`Revoked the API token ${name}` : t`Revoked an API token`, icon: "key" };
        case "token.deploy_repository":
          return {
            title: name ? t`Updated the status repository for ${name}` : t`Updated a deploy token's status repository`,
            icon: "key",
          };
        case "git_hook.create":
          return {
            title: name ? t`Turned on deploy on push for ${name}` : t`Turned on deploy on push`,
            icon: "commit",
          };
        case "git_hook.rotate":
          return {
            title: name ? t`Gave ${name}'s deploy on push a new secret` : t`Gave deploy on push a new secret`,
            icon: "key",
          };
        case "git_hook.delete":
          return {
            title: name ? t`Turned off deploy on push for ${name}` : t`Turned off deploy on push`,
            icon: "commit",
          };
        case "git_hook.role":
          return {
            title: name
              ? t`Changed whether ${name}'s deploy on push waits for a person`
              : t`Changed whether deploy on push waits for a person`,
            icon: "shield",
          };
        case "git_hook.test":
          return {
            title: name ? t`Asked GitLab to send a test push for ${name}` : t`Asked GitLab to send a test push`,
            icon: "commit",
          };
        case "git_hook.refused":
          return {
            title: name
              ? t`Refused a push to ${name} whose secret didn't match`
              : t`Refused a push whose secret didn't match`,
            icon: "shield",
            tone: "warning",
          };
        case "github_app.install":
          return {
            title: name ? t`Added an installation of the GitHub App ${name}` : t`Added an installation of a GitHub App`,
            icon: "commit",
          };
        case "github_app.uninstall":
          return {
            title: name
              ? t`GitHub removed an installation of the GitHub App ${name}`
              : t`GitHub removed an installation of a GitHub App`,
            icon: "commit",
            tone: "warning",
          };
        case "github_app.rotate_secret":
          return {
            title: name
              ? t`Gave the GitHub App ${name} a new webhook secret`
              : t`Gave a GitHub App a new webhook secret`,
            icon: "key",
          };
        case "github_app.replace_key":
          return {
            title: name ? t`Gave the GitHub App ${name} a new private key` : t`Gave a GitHub App a new private key`,
            icon: "key",
          };
        case "github_app.remove":
          return { title: name ? t`Removed the GitHub App ${name}` : t`Removed a GitHub App`, icon: "commit" };
        case "sign_in_link.create":
          return {
            title: name ? t`Made a one-time sign-in link for ${name}` : t`Made a one-time sign-in link`,
            icon: "link",
          };
        case "claim_link.create":
          return { title: t`Made a link to claim this install`, icon: "link" };
        case "join_token.create":
          return { title: t`Made a join ticket for a new server`, icon: "server" };
        case "join_token.revoke":
          return { title: t`Revoked a join ticket nobody used`, icon: "server" };
        case "backup_destination.test": {
          // The storage's host, which no resource names.
          const host = name || event.subject?.id || "";
          return { title: host ? t`Tested backup storage at ${host}` : t`Tested backup storage`, icon: "archive" };
        }
        case "certificate.deliver":
          // A certificate's key by DNS, sent to the server: its names are in the record, never the key.
          return {
            title: name
              ? t`Sent a certificate's key, proven by DNS, to ${name}`
              : t`Sent a certificate's key, proven by DNS, to a server`,
            icon: "key",
          };
        case "certificate.key_downloaded":
          // A domain certificate's private key downloaded by an admin after passkey step-up.
          return {
            title: name
              ? t`Downloaded the certificate private key for ${name}`
              : t`Downloaded a certificate's private key`,
            icon: "key",
          };
        case "certificate.revoke":
          // A key by DNS a server that's gone had, revoked with the CA once its certificate had another.
          return {
            title: name
              ? t`Revoked a certificate's key ${name} had, as it's gone`
              : t`Revoked a certificate's key a server that's gone had`,
            icon: "key",
          };
        case "cloudflare.write": {
          // A step a change took at a DNS provider, said for what it did: a DNS record, or a tunnel's rule (ADR 0104, ADR 0136).
          const cf = event.cloudflare;
          const name = cf?.name ?? "";
          const where = cf?.target ?? "";
          const providerName = providerDisplayName(cf?.providerKind);
          let title = t`Wrote ${name} at ${providerName}, in ${where}`;
          switch (cf?.name ? cf.action : undefined) {
            case undefined:
              title = t`Wrote at ${providerName} for a domain`;
              break;
            case ProviderAction.CREATE_RECORD:
              title = t`Published ${name} at ${providerName}, in ${where}`;
              break;
            case ProviderAction.DELETE_RECORD:
              title = t`Removed ${name}'s DNS record at ${providerName}, in ${where}`;
              break;
            case ProviderAction.REPLACE_RECORD:
              title = t`Replaced the DNS record made in ${providerName} for ${name}, in ${where}`;
              break;
            case ProviderAction.TAKE_ON_RECORD:
              title = t`Took on the DNS record made in ${providerName} for ${name}, in ${where}`;
              break;
            case ProviderAction.RESTORE_RECORD:
              title = t`Put back the DNS record for ${name} at ${providerName}, in ${where}`;
              break;
            case ProviderAction.ADD_RULE:
              title = t`Added ${name} to the tunnel ${where}`;
              break;
            case ProviderAction.REMOVE_RULE:
              title = t`Removed ${name} from the tunnel ${where}`;
              break;
            case ProviderAction.TAKE_ON_RULE:
              title = t`Took on ${name} in the tunnel ${where}`;
              break;
            case ProviderAction.MOVE_RULE:
              title = t`Moved ${name} in the tunnel ${where} to the server's proxy`;
              break;
            case ProviderAction.RESTORE_RULE:
              title = t`Put back ${name}'s rule made in Cloudflare, in the tunnel ${where}`;
              break;
            case ProviderAction.SET_ZONE_MODE:
              title = t`Set ${name}'s SSL mode at Cloudflare`;
              break;
          }
          return { title, icon: "globe" };
        }
        case "cloudflare.gone": {
          // What the drift timer found gone at the DNS provider, which nothing puts back on its own.
          const cf = event.cloudflare;
          const providerName = providerDisplayName(cf?.providerKind);
          return {
            title: cf?.name
              ? t`${cf.name} is gone from ${cf.target} at ${providerName}`
              : t`Something Dockwell published at ${providerName} is gone`,
            icon: "globe",
            tone: "warning",
          };
        }
        case "cloudflare.replaced": {
          // An edit saved in Cloudflare between Dockwell's read of a tunnel and its write, which the write replaced.
          const cf = event.cloudflare;
          const target = cf?.target ?? "";
          const rule = cf?.name ?? "";
          return {
            title: !cf?.name
              ? t`Replaced an edit made in Cloudflare`
              : cf.action === ProviderAction.REMOVE_RULE
                ? t`Replaced an edit to ${target} made in Cloudflare, removing ${rule}`
                : t`Replaced an edit to ${target} made in Cloudflare, adding ${rule}`,
            icon: "globe",
            tone: "warning",
          };
        }
        case "cloudflare.withdrawn": {
          // A fleet route's record of one server, taken out while that server is unhealthy (ADR 0120).
          const cf = event.cloudflare;
          return {
            title: cf?.name
              ? t`Took a server's record of ${cf.name} out of DNS while it's unhealthy`
              : t`Took a server's record out of DNS while it's unhealthy`,
            icon: "globe",
            tone: "warning",
          };
        }
        case "cloudflare.restored": {
          // The same record, back once its server is healthy again.
          const cf = event.cloudflare;
          return {
            title: cf?.name
              ? t`Put a server's record of ${cf.name} back in DNS, as it's healthy again`
              : t`Put a server's record back in DNS, as it's healthy again`,
            icon: "globe",
          };
        }
        case "cloudflare.kept": {
          // A record made by hand that couldn't go back, as its name held another: the DNS provider keeps a copy.
          const cf = event.cloudflare;
          const providerName = providerDisplayName(cf?.providerKind);
          return {
            title: cf?.name
              ? t`Kept a copy of ${cf.name}'s record made in ${providerName}, as the name holds another now`
              : t`Kept a copy of a record made in ${providerName}`,
            icon: "globe",
            tone: "warning",
          };
        }
        case "cloudflare.let_go": {
          // A record edited at the DNS provider (such as a changed ownership comment):
          // drift reports it as changed (not gone), and teardown/withdrawal lets go and leaves it untouched (C4, D8).
          const cf = event.cloudflare;
          const providerName = providerDisplayName(cf?.providerKind);
          return {
            title: cf?.drift
              ? cf.name
                ? t`${cf.name} in ${cf.target} at ${providerName} was edited outside Dockwell; its record stays as edited`
                : t`A DNS record at ${providerName} was edited outside Dockwell; it stays as edited`
              : cf?.name
                ? t`Let go of ${cf.name} in ${cf.target} at ${providerName}; its record stays as edited`
                : t`Let go of a DNS record at ${providerName}; the record stays as edited`,
            icon: "globe",
            tone: "warning",
          };
        }
        case "dns_provider.resume":
          return { title: t`Resumed provider work after a restore`, icon: "globe" };
        case "dns_provider.check":
          // A saved DNS provider's token, used again to write and delete a record in its zones.
          return {
            title: name ? t`Checked the DNS provider ${name}, writing in its zones` : t`Checked a DNS provider`,
            icon: "globe",
          };
        case "dns_provider.check_typed":
          // A newly typed main token checked alongside a saved provider's tunnel token.
          return {
            title: name
              ? t`Checked a new API token for ${name} with its saved tunnel token`
              : t`Checked a new API token with a saved tunnel token`,
            icon: "globe",
          };
        case "secret.reveal":
          return { title: name ? t`Revealed the secret ${name}` : t`Revealed a secret`, icon: "eye" };
        case "secret.copy":
          // A restore into a new database copies the original's root password into its plan (ADR 0106).
          return {
            title: name ? t`Copied the secret ${name} into a new database` : t`Copied a secret into a new database`,
            icon: "key",
          };
        case "service.value_reveal": {
          // One of an app's own values, by its name: the app is the subject, and the value is never kept.
          const value = event.subject?.valueName ?? "";
          return {
            title:
              value && name
                ? t`Revealed the value ${value} of ${name}`
                : value
                  ? t`Revealed the value ${value} of an app`
                  : t`Revealed a value an app sets`,
            icon: "eye",
          };
        }
        case "secrets.rotate_key":
          return { title: t`Rotated the key that wraps every secret`, icon: "key" };
      }
      return { title: event.action, icon: event.kind === EventKind.SERVER ? "server" : "users" };
    },
    [t, i18n, time, rolePhrase, known, named],
  );
}

/** What a push to an app's hook came to (ADR 0046). */
function describePush(event: Event, i18n: I18n): Described {
  const name = event.subject?.name || i18n._(msg`an app`);
  const delivery = event.push?.delivery;
  const ref = (delivery?.ref ?? "").replace(/^refs\/(heads|tags)\//, "");
  const commit = (delivery?.commit ?? "").slice(0, 7);
  switch (delivery?.outcome) {
    case GitHookOutcome.DEPLOYING:
      return { title: i18n._(msg`A push to ${ref} started a deploy of ${commit} to ${name}`), icon: "commit" };
    case GitHookOutcome.NEEDS_PERSON:
      return {
        title: i18n._(msg`A push to ${ref} planned ${commit} for ${name}, which waits for a person to apply it`),
        icon: "commit",
        tone: "warning",
      };
    case GitHookOutcome.QUEUED:
      return { title: i18n._(msg`A push to ${ref} waits for the deploy of ${name} under way`), icon: "commit" };
    case GitHookOutcome.NOTHING_NEW:
      return { title: i18n._(msg`A push to ${ref} found ${name} runs ${commit} already`), icon: "commit" };
    case GitHookOutcome.SUPERSEDED:
      return { title: i18n._(msg`A newer push to ${ref} took the place of one for ${name}`), icon: "commit" };
    case GitHookOutcome.FAILED:
      return { title: i18n._(msg`A push to ${ref} deployed nothing to ${name}`), icon: "commit", tone: "warning" };
  }
  return { title: i18n._(msg`A push that ${name} doesn't build`), icon: "commit" };
}

/** Whether a health event stands for a service that keeps changing, which the server tells as one event that goes on. */
export function keepsChanging(event: Event): boolean {
  return (event.health?.flips ?? 0) > 0 && event.health?.since !== undefined;
}

/**
 * When what an event tells of happened: for a change of health, when the service came
 * to it, which the server tells once it has lasted, up to 30 s on; for one that keeps
 * changing, the last time it was told, as it goes on. Otherwise the event's time.
 */
export function happenedAt(event: Event): Date {
  const since = event.health?.since;
  if (since && !keepsChanging(event)) return timestampDate(since);
  return event.time ? timestampDate(event.time) : new Date(0);
}

/**
 * How a service's health changed. The server tells of a state that lasted, as it
 * happened, and of a service that keeps changing as one event, which says how often
 * since when (useHealthEventWords), and what it keeps falling to.
 */
/** An alert that fired or resolved, or a mute that began or ended, as Activity's mock says them. */
/**
 * What an alert says, in the panel's language, from its fields: the condition, what
 * it's about, where, and a value. An event from before alerts carried them says
 * its title as it was sent, in English.
 */
export function alertTitle(
  a: Pick<
    NonNullable<Event["alert"]>,
    "condition" | "subjectName" | "subjectSummaryMessage" | "serverName" | "variant" | "where" | "value" | "title"
  >,
  i18n: I18n,
): string {
  const subject = a.subjectSummaryMessage
    ? summaryMessageText(a.subjectSummaryMessage, a.subjectName, i18n)
    : a.subjectName;
  const server = a.serverName;
  const where = a.where;
  const value = a.value;
  if (a.variant === "cloud_entry_unavailable") return i18n._(msg`${subject} has no ingress server to serve it`);
  if (a.variant === "cloud_entry_manual_detached")
    return i18n._(msg`${subject}'s DNS points at a Hetzner Cloud entry with no servers`);
  if (a.variant === "cloud_entry_manual_removed")
    return i18n._(msg`${subject}'s DNS may still point at the removed Hetzner Cloud entry`);
  if (a.variant === "cloud_entry_targets") return i18n._(msg`${subject} has no healthy Hetzner entry targets`);
  if (a.variant === "fleet_move_cleanup" || a.variant === "fleet_move_cleanup_retry") {
    return i18n._(msg`${subject} moved, cleanup pending`);
  }
  switch (a.condition) {
    case AlertRule_Condition.SERVICE_DOWN:
      switch (a.variant) {
        case "unhealthy":
          return i18n._(msg`${subject} fails its health check on ${server}`);
        case "not_running":
          return i18n._(msg`${subject} isn't running on ${server}`);
        case "flapping":
          return i18n._(msg`${subject} keeps going down on ${server}`);
        case "restarting":
          return i18n._(msg`${subject} keeps restarting on ${server}`);
      }
      break;
    case AlertRule_Condition.DATABASE_UNREACHABLE:
      if (subject && server) return i18n._(msg`${subject} on ${server} can't reach its database`);
      break;
    case AlertRule_Condition.SERVER_UNREACHABLE:
      if (a.variant === "fleet_replica_replaced") return i18n._(msg`Replaced a lost replica of ${subject}`);
      if (a.variant === "fleet_replacement_blocked") return i18n._(msg`Could not replace a lost replica of ${subject}`);
      return i18n._(msg`${server} can't be reached`);
    case AlertRule_Condition.DISK_FULL:
      return i18n._(msg`${server}'s disk ${where} is ${value}% full`);
    case AlertRule_Condition.MEMORY_HIGH:
      return i18n._(msg`${server} uses ${value}% of its memory`);
    case AlertRule_Condition.CERTIFICATE_EXPIRING:
      return value <= 0
        ? i18n._(msg`${subject}'s certificate has ended`)
        : plural(value, {
            one: `${subject}'s certificate ends within a day`,
            other: `${subject}'s certificate ends in # days`,
          });
    case AlertRule_Condition.CERTIFICATE_FAILED:
      return i18n._(msg`${subject} has no certificate`);
    case AlertRule_Condition.BACKUP_FAILED:
      return a.variant === "copy"
        ? i18n._(msg`The backup of ${subject} didn't reach ${where}`)
        : i18n._(msg`The backup of ${subject} failed`);
    case AlertRule_Condition.BACKUP_LATE:
      return i18n._(msg`The backup of ${subject} is late`);
    case AlertRule_Condition.CHECK_DOWN:
      if (where) return i18n._(msg`${where} is down`);
      break;
    case AlertRule_Condition.CHANGE_FAILED:
      return i18n._(msg`A change failed: ${subject}`);
    case AlertRule_Condition.RESTORE_DRILL_FAILED:
      return i18n._(msg`The newest checked backup of ${subject} doesn't restore`);
    case AlertRule_Condition.RESTORE_DRILL_LATE:
      return i18n._(msg`No restore check of ${subject} has passed lately`);
    case AlertRule_Condition.UPDATE_AVAILABLE:
      return a.variant === "major"
        ? i18n._(msg`A major update of ${subject} is out: ${where}`)
        : i18n._(msg`An update of ${subject} is out: ${where}`);
    case AlertRule_Condition.CATALOG_SOURCE_STUCK:
      return i18n._(msg`The catalog ${subject} can't follow its branch`);
    case AlertRule_Condition.DOMAIN_UNPUBLISHED:
      return i18n._(msg`What Dockwell published in ${subject} at Cloudflare is gone`);
    case AlertRule_Condition.DNS_MOVE_STALLED:
      switch (a.variant) {
        case "dns_move_nameservers":
          return i18n._(msg`${subject} waits for its nameservers to point at ${where}`);
        case "dns_move_unjoined":
          return i18n._(msg`${subject}'s move to ${where} waits for other domains in the zone to join`);
        case "dns_move_unjoined_after_switch":
        case "dns_move_blocked_after_switch":
          return server
            ? i18n._(msg`${server} is still on the old provider after ${subject} switched to ${where}`)
            : i18n._(msg`Other domains in ${subject} are still on the old provider after it switched to ${where}`);
        case "dns_move_zone_other_connection":
          return server
            ? i18n._(msg`${subject}'s move to ${where} is held by ${server} on another connection`)
            : i18n._(msg`${subject}'s move to ${where} is held by a domain on another connection`);
        case "dns_move_zone_records_unreadable":
          return i18n._(msg`${subject}'s move to ${where} waits because zone records couldn't be read`);
        case "dns_move_zone_blocked":
          return i18n._(msg`${subject}'s move to ${where} is held by a domain in the zone that can't join`);
        case "dns_move_standalone_siblings":
          return i18n._(msg`${subject}'s move to ${where} waits because other domains share its zone`);
        case "dns_move_standalone_wildcard":
          return i18n._(msg`${subject}'s move to ${where} waits because a shared wildcard certificate uses its zone`);
        case "dns_move_multi_zone_cert":
          return i18n._(msg`${subject}'s move to ${where} is held by a multi-zone shared certificate`);
        case "dns_move_wildcard_after_switch":
          return i18n._(
            msg`A shared certificate in ${subject} is still on the old provider after switching to ${where}`,
          );
        case "dns_move_dnssec":
          return i18n._(msg`${subject} waits for DNSSEC to be turned off before it moves to ${where}`);
        case "dns_move_delegation":
          return i18n._(msg`Public DNS can't confirm ${subject}'s nameservers for its move to ${where}`);
        case "dns_move_cant_read":
          return i18n._(msg`This server can't read public DNS for ${subject}'s move to ${where}`);
        case "dns_move_propagation":
          return i18n._(msg`Public DNS still serves ${subject}'s old nameservers for its move to ${where}`);
        case "dns_move_return":
          return i18n._(msg`Public DNS still serves ${where}'s nameservers as ${subject} returns`);
        case "dns_move_destination":
          return i18n._(msg`${where} doesn't hold every record ${subject} needs to move`);
        case "dns_move_batch_destination":
          return i18n._(msg`${where} doesn't hold every record ${server} needs for ${subject}'s move`);
        case "dns_move_serving":
          return i18n._(msg`No server serves ${subject}, so its move to ${where} waits`);
        case "dns_move_batch_serving":
          return i18n._(msg`${server} has no serving server, so ${subject}'s move to ${where} waits`);
        case "dns_move_finish":
          return i18n._(msg`${subject} is ready to finish its move to ${where}`);
        case "dns_move_finish_cleanup":
          return i18n._(msg`${subject}'s move to ${where} didn't finish cleaning up`);
        case "dns_move_cancel_cleanup":
          return i18n._(msg`${subject}'s cancelled move to ${where} didn't finish cleaning up`);
        case "dns_move_release":
          return i18n._(msg`Releasing ${subject}'s DNS management didn't finish`);
      }
      break;
    case AlertRule_Condition.DNS_MOVE_COVERAGE:
      if (a.variant === "dns_move_unjoined_after_switch" || a.variant === "dns_move_blocked_after_switch")
        return server
          ? i18n._(msg`${server} is still on the old provider after ${subject} switched to ${where}`)
          : i18n._(msg`Other domains in ${subject} are still on the old provider after it switched to ${where}`);
      if (a.variant === "dns_move_other_gap")
        return i18n._(msg`Public DNS sends ${subject}'s visitors to nameservers that don't answer for it`);
      return i18n._(msg`${where} doesn't answer for ${subject}`);
    case AlertRule_Condition.OWNER_DNS_STALE:
      return i18n._(msg`${subject}'s DNS needs attention`);
    case AlertRule_Condition.FLEET_UNPROVEN:
      return i18n._(msg`An automatic change waits for a server that serves ${subject}`);
    case AlertRule_Condition.DNS_MOVE_PARTIAL:
      return server
        ? i18n._(msg`${where} doesn't answer for ${subject} on ${server}`)
        : i18n._(msg`One of ${where}'s nameservers doesn't answer for ${subject}`);
    case AlertRule_Condition.DATABASE_FAILOVER:
      switch (a.variant) {
        case "failover_completed":
        case "failover_completed_sync":
        case "failover_completed_cache":
          return i18n._(msg`${subject} failed over from ${server} to ${where}`);
        case "failover_sync_stalled":
          return i18n._(msg`Writes on ${subject} are waiting on synchronous standby ${server}`);
        case "failover_held_back":
          return i18n._(msg`Automatic failover for ${subject} was held back`);
        case "failover_failed":
        case "relay_applier_failed":
        case "relay_applier_stalled":
          return i18n._(msg`Automatic failover for ${subject} failed`);
        case "failover_relay_draining":
          return i18n._(msg`${server} is still applying relay logs for ${subject}`);
        case "failover_primary_stop_pending":
          return i18n._(msg`${server} cannot confirm its database stopped`);
        case "failover_restore_mismatch":
          return i18n._(msg`Automatic failover for ${subject} is suspended after a control-plane restore`);
        case "failover_agent_downgraded":
          return i18n._(msg`${server} cannot enforce failover write leases for ${subject}`);
        case "failover_reboot_failed":
          return i18n._(msg`Automatic failover for ${subject} paused after a failed reboot on ${server}`);
        case "failover_relayed_through_control":
          return i18n._(msg`${server} and ${where} are relayed through the control server`);
      }
      break;
  }
  return a.title;
}

export function fleetAlertDetail(
  a: Pick<NonNullable<Event["alert"]>, "subjectName" | "serverId" | "serverName" | "variant" | "where"> & {
    lossBoundSeconds?: bigint;
    failoverRetryReason?: string;
  },
  i18n: I18n,
): string {
  const service = a.subjectName;
  const source = a.serverName || a.serverId;
  const target = a.where;
  switch (a.variant) {
    case "cloud_entry_manual_detached":
      if (source && target) {
        return i18n._(
          msg`Dockwell disconnected the compromised server, leaving the Hetzner Cloud entry with no servers; it stays at Hetzner and keeps billing until you review its removal. DNS for ${service} is managed outside Dockwell, so update its records by hand to point at ${source}, and review entry removal. Dockwell checks public DNS (1.1.1.1, 8.8.8.8, 9.9.9.9) and closes this alert once ${service} no longer resolves to ${target}.`,
        );
      }
      if (target) {
        return i18n._(
          msg`Dockwell disconnected the compromised server, leaving the Hetzner Cloud entry with no servers; it stays at Hetzner and keeps billing until you review its removal. DNS for ${service} is managed outside Dockwell, so restore a healthy ingress server, update DNS by hand, and review entry removal. Dockwell checks public DNS (1.1.1.1, 8.8.8.8, 9.9.9.9) and closes this alert once ${service} no longer resolves to ${target}.`,
        );
      }
      return i18n._(
        msg`Dockwell disconnected the compromised server, leaving the Hetzner Cloud entry with no servers; it stays at Hetzner and keeps billing until you review its removal. DNS for ${service} is managed outside Dockwell, so update its records by hand and review entry removal.`,
      );
    case "cloud_entry_manual_removed":
      if (source && target) {
        return i18n._(
          msg`Dockwell disconnected the compromised server and removed the Hetzner Cloud entry, but DNS for ${service} is managed outside Dockwell, so update its records by hand to point at ${source}. Dockwell checks public DNS (1.1.1.1, 8.8.8.8, 9.9.9.9) and closes this alert once ${service} no longer resolves to ${target}.`,
        );
      }
      if (target) {
        return i18n._(
          msg`Dockwell disconnected the compromised server and removed the Hetzner Cloud entry, but DNS for ${service} is managed outside Dockwell, so restore a healthy ingress server and update DNS by hand. Dockwell checks public DNS (1.1.1.1, 8.8.8.8, 9.9.9.9) and closes this alert once ${service} no longer resolves to ${target}.`,
        );
      }
      return i18n._(
        msg`Dockwell disconnected the compromised server and removed the Hetzner Cloud entry, but DNS for ${service} is managed outside Dockwell, so update its records by hand.`,
      );
    // ADR 0138, section 8: what a DNS move waits on, or a provider that doesn't answer during one.
    case "dns_move_nameservers":
      return i18n._(msg`Every record is ready at ${target}, and the registrar still points at the old provider.`);
    case "dns_move_unjoined":
      return i18n._(
        msg`Other Dockwell domains in ${service} are still on the old provider, so switching nameservers now would take them offline.`,
      );
    case "dns_move_unjoined_after_switch":
      return source
        ? i18n._(
            msg`${source} doesn't resolve while it stays on the old provider. Add it to ${service}'s move on Domains, or remove its route.`,
          )
        : i18n._(
            msg`Other Dockwell domains in ${service} don't resolve while they stay on the old provider. Add them to ${service}'s move on Domains, or remove their routes.`,
          );
    case "dns_move_blocked_after_switch":
      return source
        ? i18n._(
            msg`${source} doesn't resolve while it stays on the old provider. Update its route to publish through ${target}, or remove its route.`,
          )
        : i18n._(
            msg`Other Dockwell domains in ${service} don't resolve while they stay on the old provider. Update their routes to publish through ${target}, or remove their routes.`,
          );
    case "dns_move_zone_other_connection":
      return source
        ? i18n._(
            msg`${source} publishes through another connection to ${service}, so switching nameservers now would take it offline.`,
          )
        : i18n._(
            msg`Another domain in ${service} publishes through a different connection to the same zone, so switching nameservers now would take it offline.`,
          );
    case "dns_move_zone_records_unreadable":
      return i18n._(
        msg`Dockwell couldn't read DNS receipts for ${service}, so nameservers are held until every route in the zone can be checked.`,
      );
    case "dns_move_zone_blocked":
      return i18n._(
        msg`Another domain in ${service} uses a tunnel or has a Hetzner Cloud entry change or cleanup pending on the old provider, so switching nameservers now would take it offline.`,
      );
    case "dns_move_standalone_siblings":
      return i18n._(
        msg`Other Dockwell domains in the same zone are still on the old provider, so switching nameservers now would take them offline.`,
      );
    case "dns_move_standalone_wildcard":
      return i18n._(
        msg`A shared wildcard certificate in the same zone is still on the old provider, so switching nameservers outside a zone move would break its renewals.`,
      );
    case "dns_move_multi_zone_cert":
      return i18n._(
        msg`A shared certificate in ${service} also covers names outside the zone, so it can't move with the zone alone.`,
      );
    case "dns_move_wildcard_after_switch":
      return i18n._(
        msg`A shared wildcard certificate in ${service} still renews through the old provider after switching to ${target}.`,
      );
    case "dns_move_dnssec":
      return i18n._(msg`Switching nameservers while DNSSEC is on would make ${service} fail.`);
    case "dns_move_delegation":
      return i18n._(msg`Public DNS mixes the providers, points at neither, or names no zone.`);
    case "dns_move_cant_read":
      return i18n._(
        msg`Public DNS or DNSSEC couldn't be confirmed from this server. The move goes on once it can read public DNS again.`,
      );
    case "dns_move_propagation":
      return i18n._(
        msg`Resolvers kept the old delegation past its longest TTL, so some visitors still go to the provider they cached.`,
      );
    case "dns_move_return":
      return i18n._(
        msg`Resolvers kept ${target}'s delegation past its longest TTL after the registrar switched back, so some visitors still go there.`,
      );
    case "dns_move_destination":
      return i18n._(msg`The move goes on once ${target} holds a live record for each serving server.`);
    case "dns_move_batch_destination":
      return i18n._(
        msg`The zone move goes on once ${target} holds a live record for each serving server of ${source}.`,
      );
    case "dns_move_serving":
      return i18n._(msg`The move goes on once a healthy server serves ${service}.`);
    case "dns_move_batch_serving":
      return i18n._(msg`The move goes on once a healthy server serves ${source}.`);
    case "dns_move_finish":
      return i18n._(msg`Visitors go to ${target}, and old caches have expired.`);
    case "dns_move_finish_cleanup":
      return i18n._(msg`Records at the old provider are left.`);
    case "dns_move_cancel_cleanup":
      return i18n._(msg`Records at ${target} are left.`);
    case "dns_move_release":
      return i18n._(msg`Dockwell still holds its records at both providers, and route edits wait.`);
    case "dns_move_source_gap":
    case "dns_move_destination_gap":
      return i18n._(msg`Visitors public DNS sends to ${target} get no answer for ${service}.`);
    case "dns_move_other_gap":
      return i18n._(msg`Visitors get no answer for ${service} until the registrar names a provider that holds it.`);
    case "dns_move_source_partial":
    case "dns_move_destination_partial":
      return i18n._(msg`Some visitors public DNS sends to ${target} may not reach ${service}.`);
    case "fleet_replica_replaced":
      return i18n._(msg`${source} was unreachable. A replica of ${service} now runs on ${target}.`);
    case "fleet_replacement_blocked":
      return i18n._(
        msg`${source} is unreachable and ${service} has one fewer replica. Free capacity or reconnect ${source}.`,
      );
    case "fleet_move_cleanup":
      return i18n._(msg`${service} is healthy on its destination. Cleanup waits for ${source} to reconnect.`);
    case "fleet_move_cleanup_retry":
      return i18n._(msg`${service} is healthy on its destination. Cleanup failed on ${source}: ${target}.`);
    case "replica_fence_retired":
      return i18n._(
        msg`${source} lost access to Dockwell. Its old primary may still accept writes. Stop the old primary on ${source}.`,
      );
    case "failover_completed":
    case "failover_completed_cache": {
      const loss = failoverLossWords(i18n, a.lossBoundSeconds);
      const separator = i18n.locale.startsWith("zh") ? "" : " ";
      return `${loss}${separator}${i18n._(msg`Automatic failover is off until you rebuild ${source} as a replica.`)}`;
    }
    case "failover_completed_sync":
      return i18n._(
        msg`Synchronous replication lost zero committed writes, and automatic failover is now turned off until you rebuild ${source}.`,
      );
    case "failover_sync_stalled":
      return i18n._(msg`${source} has been away for 30 s, so writes on ${service} wait.`);
    case "failover_held_back": {
      const retry = failoverRetryWords(i18n, a.failoverRetryReason ?? "", source, target);
      if (retry) {
        return i18n._(msg`${retry} Writes on ${service} are unavailable while Dockwell retries.`);
      }
      return i18n._(
        msg`${source} is unreachable and automatic failover to ${target} was held back, so writes fail until ${source} recovers or you review Promote replica.`,
      );
    }
    case "failover_failed":
      return i18n._(
        msg`${source} stopped taking writes, and automatic failover to ${target} did not confirm for ${service}. Open the change or check ${target}.`,
      );
    case "relay_applier_failed":
      return i18n._(
        msg`${target} could not apply its relay logs. Writes are unavailable. Open the change to see the SQL error, fix it, and resume promotion.`,
      );
    case "relay_applier_stalled":
      return i18n._(
        msg`${target} stopped making progress on its relay logs. Writes are unavailable. Check replication and resume promotion.`,
      );
    case "failover_relay_draining":
      return i18n._(
        msg`${source} is still applying received relay logs. Writes are unavailable until it finishes. Check the standby for a long transaction or a blocking lock.`,
      );
    case "failover_primary_stop_pending":
      return i18n._(
        msg`${source} cannot confirm its old database process stopped, so writes fail and automatic failover waits. Check Docker on ${source}.`,
      );
    case "failover_restore_mismatch":
      return i18n._(
        msg`${source} already moved ahead of this backup for ${service}, so write leases and automatic failover are suspended.`,
      );
    case "failover_agent_downgraded":
      return i18n._(
        msg`${source} cannot enforce failover write leases for ${service}, so automatic failover stays paused until its agent is updated.`,
      );
    case "failover_reboot_failed":
      return i18n._(
        msg`${source} did not finish its planned reboot, so automatic failover stays paused until ${source} recovers or you review Promote replica on ${target}.`,
      );
    case "failover_relayed_through_control":
      return i18n._(
        msg`The private network path between ${source} and ${target} relays through the control server, so a control-server outage could break peer lease renewal for ${service}.`,
      );
    default:
      return "";
  }
}

function describeAlert(event: Event, i18n: I18n): Described {
  const a = event.alert;
  const title = a ? alertTitle(a, i18n) : "";
  const rule = a?.rule ?? "";
  const server = a?.serverName || event.subject?.name || i18n._(msg`a server`);
  const until = a?.until ? formatDateTime(timestampDate(a.until), i18n.locale) : "";
  switch (event.action) {
    case "alert.firing":
      return {
        title: i18n._(msg`Alert opened: ${title}`),
        icon: "alert",
        tone: a?.severity === AlertRule_Severity.CRITICAL ? "critical" : "warning",
      };
    case "alert.resolved":
      return { title: i18n._(msg`Resolved: ${title}`), icon: "alert" };
    case "alert.acknowledge": {
      // Taken over from someone, the event says from whom, so it stands without the one before it.
      const from = a?.takenFrom ? a.takenFrom.name || a.takenFrom.id : "";
      return from
        ? { title: i18n._(msg`Took over the alert from ${from}: ${title}`), icon: "alert" }
        : { title: i18n._(msg`Acknowledged the alert: ${title}`), icon: "alert" };
    }
    case "alert.unacknowledge":
      return { title: i18n._(msg`Took back the acknowledgement of the alert: ${title}`), icon: "alert" };
    case "alert.mute":
      return rule
        ? { title: i18n._(msg`Muted the alert rule ${rule} until ${until}`), icon: "alert" }
        : { title: i18n._(msg`Muted the alerts of ${server} until ${until}`), icon: "alert" };
    case "alert.unmute":
      return rule
        ? { title: i18n._(msg`Ended the mute of the alert rule ${rule}`), icon: "alert" }
        : { title: i18n._(msg`Ended the mute of ${server}'s alerts`), icon: "alert" };
    case "alert_check.run": {
      // Who ran which uptime check now, of which host, and whether it passed (#832).
      const name = a?.subjectName ?? "";
      const host = a?.where ?? "";
      const passed = a?.value === 1;
      if (a?.variant === "not_kept") {
        return { title: i18n._(msg`Checked ${name} (${host}) now, and its answer wasn't kept`), icon: "alert" };
      }
      const title = passed
        ? i18n._(msg`Checked ${name} (${host}) now, which answered`)
        : i18n._(msg`Checked ${name} (${host}) now, which didn't answer as it should`);
      return passed ? { title, icon: "alert" } : { title, icon: "alert", tone: "warning" };
    }
    case "alert.test": {
      // Who tested which channel, of which type, at which host, and whether it arrived.
      const name = a?.subjectName ?? "";
      const kind = a?.variant ?? "";
      const host = a?.where ?? "";
      const arrived = a?.value === 1;
      const title = name
        ? arrived
          ? i18n._(msg`Sent a test to ${name} (${kind}, ${host}), which arrived`)
          : i18n._(msg`Sent a test to ${name} (${kind}, ${host}), which didn't arrive`)
        : arrived
          ? i18n._(msg`Sent a test to a new ${kind} channel at ${host}, which arrived`)
          : i18n._(msg`Sent a test to a new ${kind} channel at ${host}, which didn't arrive`);
      return arrived ? { title, icon: "alert" } : { title, icon: "alert", tone: "warning" };
    }
  }
  return { title: event.action, icon: "alert" };
}

function describeHealth(event: Event, i18n: I18n): Described {
  const name = event.subject?.name || event.subject?.id || i18n._(msg`A service`);
  const server = event.health?.serverName || i18n._(msg`its server`);
  if (keepsChanging(event)) {
    const tone =
      event.health?.state === HealthState.UNHEALTHY
        ? "warning"
        : event.health?.state === HealthState.PAUSED
          ? undefined
          : "critical";
    return { title: i18n._(msg`${name} keeps changing on ${server}`), icon: "activity", ...(tone ? { tone } : {}) };
  }
  switch (event.health?.state) {
    case HealthState.UNHEALTHY:
      return { title: i18n._(msg`${name} turned unhealthy on ${server}`), icon: "activity", tone: "warning" };
    case HealthState.NOT_RUNNING:
      return { title: i18n._(msg`${name} stopped running on ${server}`), icon: "activity", tone: "critical" };
    case HealthState.PAUSED:
      // Grey, as its state is: someone paused it, which is news, not trouble of its own.
      return { title: i18n._(msg`${name} was paused on ${server}`), icon: "activity" };
    case HealthState.HEALTHY:
      return { title: i18n._(msg`${name} is healthy again on ${server}`), icon: "activity" };
    case HealthState.NO_CHECK:
      return { title: i18n._(msg`${name} is running again on ${server}`), icon: "activity" };
  }
  return { title: i18n._(msg`The health of ${name} changed on ${server}`), icon: "activity" };
}

/** What a health event says beyond its title. */
export interface HealthEventWords {
  /** Its state, as a shape, a word and a colour. */
  look(event: Event): { status: Status; word: string } | undefined;
  /** What its check last said, and how often it changed, for one that keeps changing. */
  detail(event: Event): string;
  /** How often it changed, and over how long, for one that keeps changing, or nothing. */
  flips(event: Event): string;
}

export function useHealthEventWords(): HealthEventWords {
  const { t } = useLingui();
  const time = useTimeWords();
  return useMemo<HealthEventWords>(() => {
    const flips = (event: Event): string => {
      const count = event.health?.flips ?? 0;
      if (count === 0) return "";
      const since = event.health?.since;
      if (!since || !event.time) {
        // Told before the server said since when: it counted the times in between.
        return plural(count, {
          one: "It changed once more since the last of these.",
          other: "It changed # more times since the last of these.",
        });
      }
      const span = time.span(Math.max(timestampDate(event.time).getTime() - timestampDate(since).getTime(), 0));
      return plural(count, { one: `It changed once in ${span}.`, other: `It changed # times in ${span}.` });
    };
    return {
      flips,
      look(event) {
        switch (event.health?.state) {
          case HealthState.UNHEALTHY:
            return { status: "degraded", word: t`Unhealthy` };
          case HealthState.NOT_RUNNING:
            return { status: "down", word: t`Not running` };
          case HealthState.PAUSED:
            return { status: "stopped", word: t`Paused` };
          case HealthState.HEALTHY:
            return { status: "healthy", word: t`Healthy` };
          case HealthState.NO_CHECK:
            return { status: "running", word: t`Running` };
        }
        return undefined;
      },
      detail(event) {
        const said = event.health?.output ?? "";
        return [said.charAt(0).toUpperCase() + said.slice(1), flips(event)].filter(Boolean).join(" · ");
      },
    };
  }, [t, time]);
}

function describeChange(
  change: Change,
  summaries: ReadonlyMap<string, string>,
  i18n: I18n,
  known: KnownNames,
): Described {
  const reverted = change.reverts ? summaries.get(change.reverts) : undefined;
  // A change made in a project the reader can't see, which restarts something of theirs,
  // is said in Dockwell's words, not its author's (ADR 0084).
  let title = change.elsewhere?.editsElsewhere
    ? i18n._(msg`A change in a project you can't see`)
    : shownSummary(change, i18n, known);
  if (reverted !== undefined && !change.summaryMessage && !change.elsewhere?.editsElsewhere) {
    const inner = reverted;
    title = i18n._(change.rollback ? msg`Roll back ${inner}` : msg`Undo: ${reverted}`);
  }
  const icon = changeIcon(change);
  switch (change.state) {
    case ChangeState.FAILED:
      return { title, icon, tone: "critical" };
    case ChangeState.APPLYING:
      return { title, icon, tone: "cobalt" };
  }
  return change.rollback ? { title, icon, tone: "warning" } : { title, icon };
}

/**
 * The private network paths Dockwell moved servers to on its own, as their tests
 * chose them (ADR 0127), in words of the reader's language, where the summary is
 * the control plane's English. Undefined for any other change.
 */
/**
 * A change's summary as the timeline says it, which an undo of it names too: the
 * panel's own words where it has them, else its author's.
 */
export function shownSummary(change: Change, i18n: I18n, known: KnownNames = NO_NAMES): string {
  const summary = changeTitle(change, i18n, known);
  const accepted = change.plan?.waveConstraints.filter((r) => r.kind === "fleet" && r.acceptedDowntime);
  if (!accepted?.length || change.elsewhere?.editsElsewhere) return summary;
  const domains = new Intl.ListFormat(i18n.locale).format([...new Set(accepted.map((r) => r.name))].sort());
  return i18n._(msg`${summary} · Downtime accepted for ${domains}`);
}

function changeTitle(change: Change, i18n: I18n, known: KnownNames): string {
  if (change.summaryMessage) return summaryMessageText(change.summaryMessage, change.summary, i18n);
  // What the change's own plan names is known too: its resources, its servers and what its notes name.
  const own = new Set<string>();
  for (const r of change.plan?.resources ?? []) if (r.resource?.name) own.add(r.resource.name);
  for (const s of change.plan?.servers ?? []) if (s.serverName) own.add(s.serverName);
  for (const n of change.plan?.notes ?? []) for (const name of n.names) own.add(name);
  const knows: KnownNames = { has: (name) => own.has(name) || known.has(name) };
  return (
    meshPathTitle(change, i18n) ??
    returnedTitle(change, i18n) ??
    summaryInWords(change.summary, i18n, knows) ??
    change.summary
  );
}

/** A server that's back, added to the domains a plan served from every server without it (ADR 0120, #1049). */
function returnedTitle(change: Change, i18n: I18n): string | undefined {
  if (change.proposedVia !== Surface.AUTOMATIC) return undefined;
  const back = (change.plan?.notes ?? []).filter((n) => n.reason === "fleet_ingress_returned" && n.names.length >= 2);
  if (back.length === 0) return undefined;
  const list = (items: string[]) =>
    new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format([...new Set(items)].sort());
  const domains = list(back.map((n) => n.names[0] ?? ""));
  const servers = list(back.map((n) => n.names[1] ?? ""));
  return i18n._(msg`Serve ${domains} from ${servers} again`);
}

function meshPathTitle(change: Change, i18n: I18n): string | undefined {
  if (change.proposedVia !== Surface.AUTOMATIC) return undefined;
  const moved = (change.plan?.notes ?? []).filter((n) => n.reason === "mesh_path_changed" && n.meshPath);
  const [one] = moved;
  if (!one?.meshPath) return undefined;
  if (moved.length === 1) {
    const { firstServer: a, secondServer: b } = one.meshPath;
    return i18n._(msg`Move ${a} and ${b} to a tested private network path`);
  }
  return plural(moved.length, {
    one: "Move # pair of servers to tested private network paths",
    other: "Move # pairs of servers to tested private network paths",
  });
}

/**
 * What a change does, at a glance, as Activity's mock marks it: an undo or rollback,
 * a restart, a deploy of an image, taking things away, or else a plan.
 */
export function changeIcon(change: Change): IconName {
  if (change.reverts) return "undo";
  if (change.restart) return "refresh";
  const intent = change.plan?.intent?.kind;
  if (intent === IntentKind.DEPLOY || intent === IntentKind.REPULL || intent === IntentKind.UPGRADE) return "deploy";
  if (intent === IntentKind.ROLL_BACK) return "undo";
  const s = change.plan?.summary;
  if (s && s.destroy > 0 && !s.create && !s.change && !s.replace) return "trash";
  return "commit";
}

/** A change's plan in brief: "2 to create · 1 to delete". Empty when it changes nothing. */
export function useCounts(): (change: Change) => string {
  const { t } = useLingui();
  return useMemo(
    () => (change: Change) => {
      const s = change.plan?.summary;
      if (!s) return "";
      const parts: string[] = [];
      if (s.create) parts.push(t`${s.create} to create`);
      if (s.change) parts.push(t`${s.change} to update`);
      // A restart replaces what runs as it was, which is no replace to whoever asked for it.
      if (s.replace) parts.push(change.restart ? t`${s.replace} to restart` : t`${s.replace} to replace`);
      if (s.destroy) parts.push(t`${s.destroy} to delete`);
      return parts.join(" · ");
    },
    [t],
  );
}

/**
 * How far an applying change has got: "1 of 3 steps done", counting the
 * steps that ran to the end, not one that failed or was skipped. Empty
 * with no steps.
 */
export function useProgress(): (change: Change) => string {
  // The words change with the locale, which t carries.
  const { t } = useLingui();
  // biome-ignore lint/correctness/useExhaustiveDependencies: t marks a change of locale
  return useMemo(
    () => (change: Change) => {
      const total = change.steps.length;
      if (total === 0) return "";
      const done = change.steps.filter((s) => s.state === StepState.DONE).length;
      return plural(total, { one: `${done} of # step done`, other: `${done} of # steps done` });
    },
    [t],
  );
}
