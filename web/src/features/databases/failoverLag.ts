// SPDX-License-Identifier: AGPL-3.0-only

import { DatabaseEngine } from "@dockwell/api";

export const MiB = 1024 * 1024;

export function cacheFailover(engine: DatabaseEngine) {
  return engine === DatabaseEngine.REDIS || engine === DatabaseEngine.VALKEY;
}
