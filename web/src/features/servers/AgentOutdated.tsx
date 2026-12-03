// SPDX-License-Identifier: AGPL-3.0-only

import { Callout } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";
import type { ReactNode } from "react";

import { reasonOf } from "../../lib/errors";
import { UpgradeAgentLink } from "./AgentUpdate";

/** Whether a read failed as the server's agent is older than the control plane. */
export function isAgentOutdated(error: unknown): boolean {
  return reasonOf(error) === "agent_outdated";
}

/**
 * A server whose agent is older than the control plane, so this page can't read
 * what it shows: said once, with Upgrade agent, the fleet action that upgrades it.
 */
export function AgentOutdated({ server, children }: { server: { id: string; name: string }; children: ReactNode }) {
  const { t } = useLingui();
  return (
    <Callout
      tone="warning"
      title={t`${server.name}'s agent is outdated`}
      actions={<UpgradeAgentLink serverIds={[server.id]} variant="primary" />}
    >
      {children}
    </Callout>
  );
}
