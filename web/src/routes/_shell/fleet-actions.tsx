// SPDX-License-Identifier: AGPL-3.0-only

import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useCallback } from "react";

import { type FleetActionSearch, isFleetActionKind } from "../../features/fleet/actionKind";
import { FleetActionPage } from "../../features/fleet/FleetActionPage";
import { FleetActionsHistory } from "../../features/fleet/FleetActionsHistory";

/** Fleet actions' place, in its URL: the list, or New fleet action, with what it targets and does. */
interface FleetActionsSearch extends FleetActionSearch {
  /** New fleet action, before anything is picked. */
  new?: boolean;
}

/**
 * Reads the servers picked on Servers, or a selector of their labels, from the URL, and the action
 * to start with, as Upgrade agent opens it, or New fleet action with neither, leaving out anything else.
 */
function readSearch(search: Record<string, unknown>): FleetActionsSearch {
  const action = search["action"];
  const picked: FleetActionSearch = isFleetActionKind(action) ? { action } : {};
  if (action === "ssh") {
    for (const field of ["account", "key", "replace", "remove", "keep", "summary"] as const) {
      const value = search[field];
      if (typeof value === "string" && !value.includes("PRIVATE KEY")) picked[field] = value;
    }
    picked.missing = search["missing"] === true;
    picked.password = search["password"] === true;
  }
  if (action === "docker" || action === "ssh") {
    const version = String(search["version"] ?? "");
    if (/^\d+(?:\.\d+\.\d+)?$/.test(version)) picked.version = version;
    const batch = Number(search["batch"]);
    const perPool = Number(search["perPool"]);
    if (Number.isSafeInteger(perPool) && perPool > 0) picked.perPool = String(perPool);
    picked.drain = search["drain"] === true;
    const pause = Number(search["pause"]);
    if (Number.isSafeInteger(batch) && batch > 0) picked.batch = String(batch);
    if (Number.isFinite(pause) && pause > 0) picked.pause = String(pause);
    picked.keepGoing = search["keepGoing"] === true;
    picked.noCanary = search["noCanary"] === true;
  }
  const servers = search["servers"];
  if (typeof servers === "string") {
    const ids = servers
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    if (ids.length > 0) return { servers: ids.join(","), ...picked };
  }
  const selector = search["selector"];
  if (typeof selector === "string" && selector.trim() !== "") return { selector, ...picked };
  const fresh = search["new"] === true || search["new"] === "true" || search["new"] === 1;
  return fresh ? { new: true, ...picked } : picked;
}

/** Whether the URL opens New fleet action, rather than the list of what the fleet ran. */
function opensTheForm(search: FleetActionsSearch): boolean {
  return Boolean(search.new || search.servers || search.selector || search.action);
}

export const Route = createFileRoute("/_shell/fleet-actions")({
  validateSearch: readSearch,
  component: function FleetActions() {
    const search = Route.useSearch();
    const navigate = useNavigate();
    const onSearch = useCallback(
      (next: FleetActionSearch, how?: { replace?: boolean }) =>
        void navigate({
          to: "/fleet-actions",
          // The form stays open as its target is cleared.
          search: opensTheForm(next) ? next : { ...next, new: true },
          replace: how?.replace ?? false,
          resetScroll: false,
        }),
      [navigate],
    );
    // What the fleet has run, until a target, an action or New fleet action opens the form (#1049, E2).
    if (!opensTheForm(search)) return <FleetActionsHistory />;
    const { new: _, ...target } = search;
    return <FleetActionPage search={target} onSearch={onSearch} />;
  },
});
