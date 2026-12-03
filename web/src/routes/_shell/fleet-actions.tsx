// SPDX-License-Identifier: AGPL-3.0-only

import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useCallback } from "react";

import { type FleetActionSearch, isFleetActionKind } from "../../features/fleet/actionKind";
import { FleetActionPage } from "../../features/fleet/FleetActionPage";

/**
 * Reads the servers picked on Servers, or a selector of their labels, from the URL, and the action
 * to start with, as Upgrade agent opens it, leaving out anything else.
 */
function readSearch(search: Record<string, unknown>): FleetActionSearch {
  const action = search["action"];
  const picked = isFleetActionKind(action) ? { action } : {};
  const servers = search["servers"];
  if (typeof servers === "string") {
    const ids = servers
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    if (ids.length > 0) return { servers: ids.join(","), ...picked };
  }
  const selector = search["selector"];
  return typeof selector === "string" && selector.trim() !== "" ? { selector, ...picked } : picked;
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
          search: next,
          replace: how?.replace ?? false,
          resetScroll: false,
        }),
      [navigate],
    );
    return <FleetActionPage search={search} onSearch={onSearch} />;
  },
});
