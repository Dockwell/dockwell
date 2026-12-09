// SPDX-License-Identifier: AGPL-3.0-only

import { useLingui } from "@lingui/react/macro";
import { useCallback } from "react";

import { formatBytes } from "../../lib/format";
import { useServerState } from "./serverState";
import { useFleetView } from "./useFleet";

/** A scheduler's reason, as the API sends it: its English, and the same in parts. */
export interface PlacementReason {
  reason: string;
  reasonCode: string;
  reasonArgs: readonly string[];
}

/**
 * Why the scheduler put a replica on a server, or didn't, in the reader's language
 * (ADR 0118, #1049): worded from the reason's code and args, as internal/scheduler's
 * Code constants list them. A code this panel doesn't know, or none, says the
 * control plane's own English.
 */
export function usePlacementReason(): (r: PlacementReason & { serverId?: string }) => string {
  const { t, i18n } = useLingui();
  const { servers } = useFleetView();
  const stateOf = useServerState();
  return useCallback(
    (r: PlacementReason & { serverId?: string }) => {
      const a = r.reasonArgs;
      const load = (free: string, memory: string, cpu: string) =>
        free
          ? t`${formatBytes(BigInt(free), i18n.locale)} memory free (${memory}%), ${cpu}% CPU free`
          : t`${memory}% memory free, ${cpu}% CPU free`;
      switch (r.reasonCode) {
        case "draining":
          return t`draining`;
        case "not_in": {
          const selector = a[0] ?? "";
          return t`not in ${selector}`;
        }
        case "cordoned":
          return t`cordoned`;
        case "arch_unknown":
          return t`hasn't said its architecture yet`;
        case "arch": {
          const [arch = "", service = "", ...runsOn] = a;
          const on = new Intl.ListFormat(i18n.locale, { style: "long", type: "disjunction" }).format(runsOn);
          return t`${arch}, and ${service} runs on ${on} alone`;
        }
        case "offline": {
          // Down, or waiting for its agent, in the word every fleet screen has for it (the review's L7).
          const listed = r.serverId ? servers?.find((s) => s.id === r.serverId) : undefined;
          const state = listed ? stateOf(listed) : undefined;
          // In lower case, as the scheduler's other reasons are (the re-check's N7).
          return state && state.kind !== "live"
            ? state.word.charAt(0).toLocaleLowerCase(i18n.locale) + state.word.slice(1)
            : t`not connected`;
        }
        case "fewer":
          return t`fewer replicas asked`;
        case "cordoned_first":
          return t`cordoned, so its replica goes first`;
        case "fewer_busiest": {
          const busy = load(a[0] ?? "", a[1] ?? "0", a[2] ?? "0");
          return t`fewer replicas asked, and it's the busiest: ${busy}`;
        }
        case "runs_already":
          return t`runs a replica already`;
        case "runs_cordoned":
          return t`runs a replica already, which stays though it's cordoned`;
        case "new": {
          const [service = "", selector = "", known = "", free = "", memory = "0", cpu = "0"] = a;
          const parts = [t`no replica of ${service} yet`];
          if (selector) parts.push(t`in ${selector}`);
          parts.push(known ? load(free, memory, cpu) : t`its load isn't known yet`);
          return parts.join(t({ message: ", ", context: "between the parts of why a server takes a replica" }));
        }
        case "runs":
          return t`runs a replica`;
        case "may_take":
          return t`may take one`;
        case "no_path": {
          // A database the service reads runs there, out of reach (ADR 0134).
          const server = a[0] ?? "";
          return t`no private path to ${server}`;
        }
        case "beside": {
          // Only the database's own server reaches it from another environment.
          const [database = "", engine = "", scope = ""] = a;
          if (scope === "cache") return t`away from ${database}, whose cache link can't be placed here`;
          return scope === "same_environment"
            ? t`away from ${database}, a ${engine} that needs a different connection across servers`
            : t`away from ${database}, a ${engine} in another environment, which only its own server reaches`;
        }
        case "beside_unknown": {
          const [database = "", server = ""] = a;
          return t`away from ${database}, whose address ${server} hasn't reported yet`;
        }
        case "old_agent": {
          // An agent on one end predates port paths, so the link can't cross (the review's H4).
          const [database = "", server = "", check = ""] = a;
          return check === "reader_check"
            ? t`away from ${database}, and the agent on ${server} can't check whether the app reaches it`
            : t`away from ${database}, and the agent on ${server} can't keep a port path`;
        }
      }
      return r.reason;
    },
    [t, i18n.locale, servers, stateOf],
  );
}

/** Why a service stays on its server if that server goes, as the API sends it. */
export interface StaysReason {
  staysReason: string;
  staysCode: string;
  staysArgs: readonly string[];
}

/**
 * Why a service stays on its server, in the reader's language (#1049's review, M1), from internal/revision's Stay*
 * codes. A code this panel doesn't know, or none, says the control plane's own English.
 */
export function useStaysReason(): (r: StaysReason) => string {
  const { t, i18n } = useLingui();
  return useCallback(
    (r: StaysReason) => {
      const [service = "", ...rest] = r.staysArgs;
      const [what = ""] = rest;
      switch (r.staysCode) {
        case "volume":
          return t`${service} keeps its data in the volume ${what} on its server`;
        case "host_path":
          return t`${service} mounts ${what} from its server`;
        case "database":
          return t`${service} runs ${what}, which keeps its data on its server`;
        case "image_volumes": {
          const paths = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(rest);
          return t`${service} keeps data at ${paths}, in a volume its image declares, on its server`;
        }
        case "unbuilt":
          return t`Dockwell can't tell whether ${service} keeps data, as it builds its image from Git and hasn't run it yet`;
        case "unread":
          return t`Dockwell can't tell whether ${service} keeps data, as ${what}'s config couldn't be read through the servers it runs on`;
        case "no_room":
          return t`No other server may take a replica of ${service}`;
      }
      return r.staysReason;
    },
    [t, i18n.locale],
  );
}
