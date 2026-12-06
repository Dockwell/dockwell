// SPDX-License-Identifier: AGPL-3.0-only

import { useLingui } from "@lingui/react/macro";
import { nextRuns, parseCron } from "../../lib/cron";
import { activeTimeZone, dateLocale, useDisplayTimeZone } from "../../lib/format";

export function useScheduleWords() {
  const { t, i18n } = useLingui();
  useDisplayTimeZone();
  const personZone = activeTimeZone();

  return (time: string, serverZone: string) => {
    switch (time) {
      case "off":
        return t`Off`;
      case "native":
        return t`Uses the package updater’s reboot settings`;
      case "distribution":
        return t`Distribution settings`;
      case "":
      case "unknown":
        return t`Unknown`;
    }
    if (!/^\d{2}:\d{2}$/.test(time)) return time;
    if (!serverZone) return t`${time} on the server`;
    const serverTime = t`${time} on the server (${serverZone})`;
    if (serverZone === personZone) return serverTime;
    const [hour, minute] = time.split(":");
    const schedule = parseCron(`${minute} ${hour} * * *`);
    if (!schedule) return serverTime;
    try {
      const next = nextRuns(schedule, Date.now(), serverZone, 1)[0];
      if (next === undefined) return serverTime;
      const comparison = new Intl.DateTimeFormat(dateLocale(i18n.locale), {
        hour: "numeric",
        minute: "2-digit",
        timeZone: personZone,
      }).format(next);
      return t`${serverTime} · ${comparison} for you`;
    } catch {
      return serverTime;
    }
  };
}
