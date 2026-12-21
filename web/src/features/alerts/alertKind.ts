// SPDX-License-Identifier: AGPL-3.0-only

import { AlertRule_Condition as Condition } from "@dockwell/api";
import { msg } from "@lingui/core/macro";
import { useLingui } from "@lingui/react/macro";

const LABELS = {
  [Condition.DRAIN_FAILING]: msg`Drain failing`,
  [Condition.CLOUD_NEEDS_REVIEW]: msg`Cloud server needs review`,
  [Condition.SERVICE_DOWN]: msg`App down`,
  [Condition.CHECK_DOWN]: msg`Uptime check`,
  [Condition.SERVER_UNREACHABLE]: msg`Server offline`,
  [Condition.DISK_FULL]: msg`Disk full`,
  [Condition.MEMORY_HIGH]: msg`High memory use`,
  [Condition.CERTIFICATE_EXPIRING]: msg`Certificate expiring`,
  [Condition.CERTIFICATE_FAILED]: msg`Certificate renewal failed`,
  [Condition.DATABASE_REPLICA]: msg`Database replica unhealthy`,
  [Condition.DATABASE_UNREACHABLE]: msg`Can't reach its database`,
  [Condition.DATABASE_FAILOVER]: msg`Database automatic failover`,
  [Condition.DOMAIN_UNPUBLISHED]: msg`Domain unpublished`,
  [Condition.DNS_MOVE_STALLED]: msg`DNS move stalled`,
  [Condition.DNS_MOVE_COVERAGE]: msg`DNS provider stopped answering`,
  [Condition.OWNER_DNS_STALE]: msg`DNS records need attention`,
  [Condition.FLEET_UNPROVEN]: msg`Change waits for a serving server`,
  [Condition.DNS_MOVE_PARTIAL]: msg`DNS provider answers in part`,
  [Condition.BACKUP_FAILED]: msg`Backup failed`,
  [Condition.BACKUP_LATE]: msg`Backup late`,
  [Condition.RESTORE_DRILL_FAILED]: msg`Restore test failed`,
  [Condition.RESTORE_DRILL_LATE]: msg`Restore test late`,
  [Condition.CHANGE_FAILED]: msg`Change failed`,
  [Condition.UPDATE_AVAILABLE]: msg`Update available`,
  [Condition.CATALOG_SOURCE_STUCK]: msg`Catalog source stalled`,
  [Condition.UNSPECIFIED]: msg`Alert`,
};

export function useAlertKind() {
  const { i18n } = useLingui();
  return (condition: Condition) => i18n._(LABELS[condition] ?? LABELS[Condition.UNSPECIFIED]);
}
