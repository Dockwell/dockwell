// SPDX-License-Identifier: AGPL-3.0-only

import { ChangeService, LinkReachProblem } from "@dockwell/api";
import { Button } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { RouterButtonLink } from "../../lib/links";
import { environmentOf } from "../apps/app";
import { useServices } from "../apps/useServices";
import { useWorkloadControls } from "../apps/workload";
import { useMay } from "../auth/may";
import { UpgradeAgentLink } from "../servers/AgentUpdate";

/**
 * What fixes a link's problem, one step away, from ADR 0134's table: Start the database, Open its logs,
 * Redeploy it, Update the agent, Open the app, or Open private network. The private network card shows its
 * own pairs, so it leaves that last one out.
 */
export function LinkProblemAction({
  problem,
  database,
  databaseId,
  app,
  appId,
  serverIds,
  privateNetwork = true,
  seenOnly = true,
}: {
  problem: LinkReachProblem;
  database: string;
  databaseId: string;
  app?: string;
  appId?: string;
  /** The servers whose agents keep the link's path, for Update the agent. */
  serverIds: readonly string[];
  /** Offer Open private network for a path that doesn't work. */
  privateNetwork?: boolean;
  /**
   * Offer the database's logs and Redeploy only where this person sees the database, as on an app's page, which
   * a viewer of another project reads. The private network card, an install admin's, offers them by its ID.
   */
  seenOnly?: boolean;
}) {
  const { t } = useLingui();
  const may = useMay();
  const services = useServices().data;
  const { changeRun, restart } = useWorkloadControls();
  const db = services?.find((s) => s.id === databaseId);
  const where = db ? { environment: environmentOf(db) } : undefined;
  const offered = databaseId !== "" && (db !== undefined || !seenOnly);
  switch (problem) {
    case LinkReachProblem.NOT_ANSWERED: {
      const resource = db?.resource;
      if (!db || !resource) return null;
      return (
        <Button
          size="sm"
          onClick={() => changeRun(resource, db.revision, true)}
          {...may(ChangeService.method.proposeChange, where).off}
        >
          <Trans>Start {database}</Trans>
        </Button>
      );
    }
    case LinkReachProblem.NO_PATH:
    case LinkReachProblem.TIMED_OUT:
      return privateNetwork ? (
        <RouterButtonLink to="/servers" size="sm">
          <Trans>Open private network</Trans>
        </RouterButtonLink>
      ) : null;
    // Only where the database is one this person can see: its logs, or a redeploy, are its project's.
    case LinkReachProblem.REFUSED:
      return offered ? (
        <RouterButtonLink to="/apps/$serviceId/logs" params={{ serviceId: databaseId }} size="sm">
          <Trans>Open {database}'s logs</Trans>
        </RouterButtonLink>
      ) : null;
    case LinkReachProblem.ADDRESS_TAKEN:
      return offered ? (
        <Button
          size="sm"
          onClick={() => restart(databaseId, undefined, t`Redeploy ${database}`)}
          {...may(ChangeService.method.restartService, where).off}
        >
          <Trans>Redeploy {database}</Trans>
        </Button>
      ) : null;
    case LinkReachProblem.AGENT_OUTDATED:
      return <UpgradeAgentLink serverIds={serverIds.filter(Boolean)} />;
    case LinkReachProblem.UNREADABLE:
      return appId && app ? (
        <RouterButtonLink to="/apps/$serviceId" params={{ serviceId: appId }} size="sm">
          <Trans>Open {app}</Trans>
        </RouterButtonLink>
      ) : null;
    default:
      return null;
  }
}
