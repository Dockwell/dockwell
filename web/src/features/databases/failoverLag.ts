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
