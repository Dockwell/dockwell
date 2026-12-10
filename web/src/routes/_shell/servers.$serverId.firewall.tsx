// SPDX-License-Identifier: AGPL-3.0-only

import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { FirewallPage, type FirewallSearch } from "../../features/servers/FirewallPage";
import { readListSearch } from "../../features/shell/list";

function readFirewallSearch(raw: Record<string, unknown>): FirewallSearch {
  const base = readListSearch(raw);
  const keepPort = typeof raw["keepPort"] === "string" && raw["keepPort"].trim() ? raw["keepPort"].trim() : undefined;
  const keepRule = typeof raw["keepRule"] === "string" && raw["keepRule"].trim() ? raw["keepRule"].trim() : undefined;
  return {
    ...base,
    ...(keepPort ? { keepPort } : {}),
    ...(keepRule ? { keepRule } : {}),
  };
}

/** What filters a server's inbound traffic. */
export const Route = createFileRoute("/_shell/servers/$serverId/firewall")({
  validateSearch: readFirewallSearch,
  component: function Firewall() {
    const { serverId } = Route.useParams();
    const search = Route.useSearch();
    const navigate = useNavigate();
    return (
      <FirewallPage
        id={serverId}
        search={search}
        onSearch={(next) =>
          void navigate({
            to: "/servers/$serverId/firewall",
            params: { serverId },
            search: next,
            replace: true,
            resetScroll: false,
          })
        }
      />
    );
  },
});
