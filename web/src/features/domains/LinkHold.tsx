// SPDX-License-Identifier: AGPL-3.0-only

import { LinkReachProblem, type TrafficLinkHold } from "@dockwell/api";
import { Trans } from "@lingui/react/macro";
import type { ReactNode } from "react";
import { LinkProblemAction } from "../databases/LinkProblemAction";

/**
 * Why a replica's link to a database on another server fails, as ADR 0134's table words it, from the replica's
 * server.
 */
export function LinkHoldReason({ hold, server }: { hold: TrafficLinkHold; server: string }) {
  const { database } = hold;
  const to = hold.databaseServer || hold.databaseServerId;
  switch (hold.problem) {
    case LinkReachProblem.NOT_ANSWERED:
      return <Trans>{database} isn't running, so its name has no address</Trans>;
    case LinkReachProblem.NO_PATH:
      return (
        <Trans>
          <span className="traffic-nowrap">{server}</span> has no working path to{" "}
          <span className="traffic-nowrap">{to}</span>
        </Trans>
      );
    case LinkReachProblem.REFUSED:
      return hold.problemPort ? (
        <Trans>
          {database} doesn't take connections on port {hold.problemPort}
        </Trans>
      ) : (
        <Trans>{database} doesn't take connections on its port</Trans>
      );
    case LinkReachProblem.TIMED_OUT:
      return <Trans>{database} didn't answer within 5 s</Trans>;
    case LinkReachProblem.ADDRESS_TAKEN:
      return <Trans>{database} came back at another address</Trans>;
    default:
      return <Trans>It can't reach {database}</Trans>;
  }
}

/** A held replica's state, in a line: held out, or kept as every replica fails (ADR 0134). */
export function LinkHoldState({ hold }: { hold: TrafficLinkHold }): ReactNode {
  const { database } = hold;
  if (hold.passedOver) return <Trans>Held out · can't reach {database}</Trans>;
  return hold.keptAlone ? (
    <Trans>Kept · an ingress reaches no other replica</Trans>
  ) : (
    <Trans>Kept · no replica reaches {database}</Trans>
  );
}

/** What fixes a held replica's link, one step away. */
export function LinkHoldAction({ hold, serverId }: { hold: TrafficLinkHold; serverId: string }) {
  return (
    <LinkProblemAction
      problem={hold.problem}
      database={hold.database}
      databaseId={hold.databaseId}
      serverIds={[serverId, hold.databaseServerId]}
    />
  );
}
