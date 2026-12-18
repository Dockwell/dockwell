// SPDX-License-Identifier: AGPL-3.0-only

import type { DrainSeries } from "@dockwell/api";
import { plural } from "@lingui/core/macro";

// An estimate is said as one: to the nearest ten past a hundred.
const about = (n: number) => (n < 100 ? n : Math.round(n / 10) * 10);

/** The series a drain adds, as its plan states them. */
export function seriesWords(s: Pick<DrainSeries, "total" | "servers" | "hosts" | "apps">) {
  const total = about(s.total);
  const hosts = about(s.hosts);
  const apps = about(s.apps);
  return plural(s.servers, {
    one: `About ${total} series from # server: ${hosts} for hosts, ${apps} for apps.`,
    other: `About ${total} series from # servers: ${hosts} for hosts, ${apps} for apps.`,
  });
}

/** Datadog's bill for what a drain sends: each series is a custom metric there. */
export function customMetricWords(total: number) {
  return plural(about(total), {
    one: "Datadog bills this as # custom metric.",
    other: "Datadog bills these as about # custom metrics.",
  });
}
