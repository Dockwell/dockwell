// SPDX-License-Identifier: AGPL-3.0-only

import { createFileRoute } from "@tanstack/react-router";
import { ServerSettingsPage } from "../../features/servers/ServerSettingsPage";

export const Route = createFileRoute("/_shell/servers/$serverId/settings")({
  component: function ServerSettings() {
    const { serverId } = Route.useParams();
    return <ServerSettingsPage key={serverId} serverId={serverId} />;
  },
});
