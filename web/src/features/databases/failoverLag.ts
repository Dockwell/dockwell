// SPDX-License-Identifier: AGPL-3.0-only

import { DatabaseEngine } from "@dockwell/api";
import type { I18n } from "@lingui/core";
import { msg } from "@lingui/core/macro";

export const MiB = 1024 * 1024;

export function cacheFailover(engine: DatabaseEngine) {
  return engine === DatabaseEngine.REDIS || engine === DatabaseEngine.VALKEY;
}

export function failoverLossWords(i18n: I18n, bound: bigint | string | undefined) {
  return bound === undefined || bound === ""
    ? i18n._(msg`Recent writes may have been lost. Dockwell could not bound the loss window.`)
    : i18n._(msg`Up to ${String(bound)} s of recent writes may have been lost.`);
}

export function failoverRetryWords(i18n: I18n, reason: string, primary: string, standby: string) {
  switch (reason) {
    case "failover_retry_change":
      return i18n._(msg`Waiting for another change to finish.`);
    case "failover_retry_primary":
      return i18n._(msg`Waiting for ${primary} to stop taking writes.`);
    case "failover_retry_standby":
      return i18n._(msg`Waiting for ${standby} to stop granting ${primary} write access.`);
    case "failover_retry_standby_update":
      return i18n._(msg`Waiting for a fresh update from ${standby}.`);
  }
  return "";
}
