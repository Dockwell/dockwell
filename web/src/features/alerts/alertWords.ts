// SPDX-License-Identifier: AGPL-3.0-only

import { durationMs } from "@bufbuild/protobuf/wkt";
import { type Alert, type AlertCheckRun, type AlertRuleInfo, AlertRule_Condition as Condition } from "@dockwell/api";
import type { I18n } from "@lingui/core";
import { msg } from "@lingui/core/macro";
import { useLingui } from "@lingui/react/macro";

import { useTimeWords } from "../../lib/time";

/** A rule's condition in words, with the saved threshold where it takes one. */
function conditionTitle(kind: Condition, threshold: number, i18n: I18n): string | undefined {
  switch (kind) {
    case Condition.SERVICE_DOWN:
      return i18n._(msg`App down`);
    case Condition.SERVER_UNREACHABLE:
      return i18n._(msg`Server unreachable`);
    case Condition.DISK_FULL:
      return i18n._(msg`Disk above ${threshold}%`);
    case Condition.MEMORY_HIGH:
      return i18n._(msg`Memory above ${threshold}%`);
    case Condition.CERTIFICATE_EXPIRING:
      return i18n._(msg`Certificate expires within ${threshold} days`);
    case Condition.CERTIFICATE_FAILED:
      return i18n._(msg`Certificate failed`);
    case Condition.BACKUP_FAILED:
      return i18n._(msg`Backup failed`);
    case Condition.BACKUP_LATE:
      return i18n._(msg`Backup late`);
    case Condition.CHANGE_FAILED:
      return i18n._(msg`Change failed`);
    case Condition.CHECK_DOWN:
      return i18n._(msg`Address down`);
    case Condition.RESTORE_DRILL_FAILED:
      return i18n._(msg`Restore check failed`);
    case Condition.RESTORE_DRILL_LATE:
      return i18n._(msg`Restore check late`);
    case Condition.UPDATE_AVAILABLE:
      // A threshold of 3 is the setting for major updates only.
      return i18n._(threshold === 3 ? msg`Major update available` : msg`Update available`);
    case Condition.CATALOG_SOURCE_STUCK:
      return i18n._(msg`Catalog stuck`);
    case Condition.DOMAIN_UNPUBLISHED:
      return i18n._(msg`Domain unpublished`);
    case Condition.DATABASE_REPLICA:
      return i18n._(msg`Database replica unhealthy`);
    case Condition.DATABASE_UNREACHABLE:
      return i18n._(msg`Can't reach its database`);
    case Condition.DATABASE_FAILOVER:
      return i18n._(msg`Database automatic failover`);
    case Condition.DNS_MOVE_STALLED:
      return i18n._(msg`DNS move stalled`);
    case Condition.DNS_MOVE_COVERAGE:
      return i18n._(msg`DNS provider stopped answering`);
    case Condition.OWNER_DNS_STALE:
      return i18n._(msg`DNS records need attention`);
    case Condition.FLEET_UNPROVEN:
      return i18n._(msg`Change waits for a serving server`);
    case Condition.DNS_MOVE_PARTIAL:
      return i18n._(msg`DNS provider answers in part`);
  }
}

export function ruleTitle(rule: AlertRuleInfo, i18n: I18n): string {
  return conditionTitle(rule.titleKind, rule.spec?.threshold ?? 0, i18n) ?? rule.title;
}

/** The condition that fired, including after a built-in rule has been edited or deleted. */
export function firingRuleTitle(alert: Alert, i18n: I18n, rule?: AlertRuleInfo): string {
  const saved = conditionTitle(alert.builtInRule, alert.ruleThreshold, i18n);
  return saved ?? (rule ? ruleTitle(rule, i18n) : "");
}

/** The incident names a person's rule as they named it. */
export function firedRuleName(alert: Alert, i18n: I18n, rule?: AlertRuleInfo): string {
  if (rule?.titleKind && !rule.builtIn && !alert.builtInRule) return rule.name;
  const title = firingRuleTitle(alert, i18n, rule);
  if (title) return title;
  const slug =
    alert.condition === Condition.SERVICE_DOWN
      ? "app-down"
      : Condition[alert.condition]?.toLowerCase().replaceAll("_", "-");
  // For older alerts from a deleted default rule the caller has the condition's title.
  return alert.ruleName === slug ? "" : alert.ruleName;
}

/** The check's explanation, for its row, its incident or a run now. */
export function useCheckReason(): (timeout: AlertCheckRun["timeout"], fallback?: string) => string {
  const { t } = useLingui();
  const time = useTimeWords();
  return (timeout, fallback = "") => {
    if (!timeout) return fallback;
    const waited = time.bound(durationMs(timeout));
    return t`No answer within ${waited}`;
  };
}
