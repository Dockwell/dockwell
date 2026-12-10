// SPDX-License-Identifier: AGPL-3.0-only

import { type DatabaseLinkedApp, LinkReachProblem, type ServiceInfo } from "@dockwell/api";
import { Glyph, STATUS } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import type { ReactNode } from "react";

import { RefLink } from "../shell/RefLink";
import "./LinkReachStatus.css";

/** A link can supply values to several services in the same environment. */
export function linkReaders(link: DatabaseLinkedApp, services: readonly ServiceInfo[] | undefined) {
  return link.app.split(", ").map((name) => ({
    name,
    service: services?.find((item) => item.resource?.scope === link.environmentId && item.resource.name === name),
  }));
}

export function LinkedAppNames({ readers }: { readers: ReturnType<typeof linkReaders> }) {
  return readers.map(({ name, service }) =>
    service ? (
      <RefLink key={name} kind="app" id={service.id} look="plain">
        {name}
      </RefLink>
    ) : (
      <span key={name}>{name}</span>
    ),
  );
}

export function LinkReachStatus({
  problem,
  port,
  rttMicros,
  idle,
  showRoundTrip,
}: {
  problem: LinkReachProblem;
  port?: number;
  rttMicros: number;
  idle?: ReactNode;
  showRoundTrip?: boolean;
}) {
  const { t, i18n } = useLingui();
  if (!problem) {
    if (!rttMicros) return idle;
    const ms = i18n.number(rttMicros / 1000, { maximumFractionDigits: 1 });
    return showRoundTrip ? (
      <span className="mesh-port-latency">
        <Trans>
          Round trip <code>{ms} ms</code>
        </Trans>
      </span>
    ) : (
      <Trans>{ms} ms</Trans>
    );
  }

  let words: ReactNode;
  switch (problem) {
    case LinkReachProblem.NOT_ANSWERED:
      words = t`The database isn't running`;
      break;
    case LinkReachProblem.NO_PATH:
      words = t`No working path`;
      break;
    case LinkReachProblem.REFUSED:
      words = port ? (
        <Trans>
          Refused on port <code>{port}</code>
        </Trans>
      ) : (
        t`Connection refused`
      );
      break;
    case LinkReachProblem.TIMED_OUT:
      words = t`No answer within 5 s`;
      break;
    case LinkReachProblem.ADDRESS_TAKEN:
      words = t`The database came back at another address`;
      break;
    case LinkReachProblem.AGENT_OUTDATED:
      words = t`An agent is out of date`;
      break;
    case LinkReachProblem.UNREADABLE:
      words = t`Dockwell can't read its database connection`;
      break;
    default:
      words = t`Can't reach the database`;
  }
  return (
    <span className="link-reach-warning">
      <Glyph shape={STATUS.degraded.shape} size={10} />
      <span>{words}</span>
    </span>
  );
}
