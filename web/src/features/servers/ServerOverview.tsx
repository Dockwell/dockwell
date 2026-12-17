// SPDX-License-Identifier: AGPL-3.0-only

import { Connection, type IngressPortHolder, IngressProblem, type IngressStatus } from "@dockwell/api";
import { Callout, PHONE_QUERY, useMediaQuery } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { RouterButtonLink } from "../../lib/links";
import { CaddyLogButton } from "../changes/CaddyLog";
import { ServerDrains } from "../drains/Drains";
import { OnePanelCallout } from "../import/OnePanelImport";
import { StopPanelCallout } from "../import/StopPanel";
import type { ListRouteProps } from "../shell/ListTools";
import { RebootCallout } from "../updates/reboot";
import { ContainersPanel } from "./ContainersPanel";
import { DiskUsePanel } from "./DiskUse";
import { FleetUnreadNote } from "./FleetNotes";
import { FleetTraffic } from "./FleetTraffic";
import { PhoneServer } from "./PhoneServer";
import { RunsHere } from "./RunsHere";
import { ServerLossPreview } from "./Scheduling";
import { ServerCallout } from "./ServerCallout";
import { ServerFrame } from "./ServerFrame";
import { ServerHistory } from "./ServerHistory";
import { ServerMeshPanel } from "./ServerMeshPanel";
import { ServerMetrics } from "./ServerMetrics";
import { AgentPanel, NetworkPanel, SystemPanel } from "./ServerPanels";
import { useFleetUnread } from "./useFleet";
import "./ServerOverview.css";

/**
 * One server's overview, as Server-Overview.dc.html has it: its live numbers, what
 * runs on it, what takes its disk, what it is, how to reach it, and its agent.
 */
export function ServerOverview({ id, search, onSearch }: { id: string } & ListRouteProps) {
  const phone = useMediaQuery(PHONE_QUERY);
  const unread = useFleetUnread();
  return (
    <ServerFrame id={id}>
      {(server) => (
        // The frame stays as wide as every other server tab, so its head and tabs never move between them; the
        // overview's own panels keep a detail page's measure.
        <div className="server-overview-body">
          {/* What it last said of itself can't stand, so that is what it says, and nothing it last said instead. */}
          {unread ? (
            <FleetUnreadNote why={unread.why} heard={unread.heard} />
          ) : phone ? null : (
            <ServerCallout server={server} />
          )}
          {!unread && server.connection === Connection.CONNECTED && server.ingress ? (
            <IngressProblemCallout serverId={server.id} ingress={server.ingress} />
          ) : null}
          <OnePanelCallout server={server} />
          <StopPanelCallout server={server} />
          <RebootCallout server={server} />
          {/* A phone leads with M-Server.dc.html's: how it is, what runs, and what happened. */}
          {phone ? (
            <>
              <PhoneServer server={server} heard={unread?.heard} />
              <ServerHistory server={server} />
            </>
          ) : (
            <>
              <ServerMetrics
                server={server}
                fourth="load"
                stale={unread !== undefined || server.connection !== Connection.CONNECTED}
              />
              <ServerHistory server={server} />
              <RunsHere server={server} />
            </>
          )}
          {/* The fleet domains it's ingress for and the replicas on it they reach, where it has any. */}
          <ServerDrains server={server.id} />
          <FleetTraffic server={server} />
          {/* How this server joins the private network and reaches its peers (#1049, E3). */}
          <ServerMeshPanel server={server} />
          <ServerLossPreview server={server} />
          {/* What fills the disks, beside the containers Dockwell didn't make once the page has room for both. */}
          <div className="server-pair">
            <DiskUsePanel server={server} />
            <ContainersPanel server={server} search={search} onSearch={onSearch} />
          </div>
          <div className="server-panels">
            <SystemPanel server={server} />
            <NetworkPanel server={server} stale={unread !== undefined} />
            <AgentPanel server={server} unknown={unread !== undefined} />
          </div>
        </div>
      )}
    </ServerFrame>
  );
}

function formatList(items: string[], locale: string): string {
  try {
    return new Intl.ListFormat(locale, { style: "long", type: "conjunction" }).format(items);
  } catch {
    return items.join(", ");
  }
}

function formatPortLabel(holder: IngressPortHolder): string {
  return holder.udp ? `${holder.port}/UDP` : String(holder.port);
}

function holderOwnerName(holder: IngressPortHolder): string {
  return holder.container || holder.process || "";
}

function TechnicalDetails({ message, portHolders }: { message?: string; portHolders?: IngressPortHolder[] }) {
  const { t } = useLingui();
  const hasHolders = (portHolders?.length ?? 0) > 0;
  const hasMessage = Boolean(message?.trim());
  if (!hasHolders && !hasMessage) {
    return null;
  }
  return (
    <details className="ingress-callout-details">
      <summary className="ingress-callout-summary">
        <Trans>Technical details</Trans>
      </summary>
      <div className="ingress-callout-detail-body">
        {hasHolders ? (
          <ul className="ingress-callout-sockets">
            {portHolders?.map((h) => {
              const proto = h.udp ? "UDP" : "TCP";
              const bind = h.address || "*";
              const owner = h.unknown
                ? t`unknown process`
                : h.container && h.process && h.container !== h.process
                  ? `${h.process} (${h.container})`
                  : holderOwnerName(h) || t`unknown process`;
              return (
                <li key={`${h.port}-${proto}-${bind}-${h.container}-${h.process}-${h.unknown}`}>
                  <span className="ingress-callout-addr">
                    {h.port}/{proto} · {bind}
                  </span>{" "}
                  <span>{owner}</span>
                </li>
              );
            })}
          </ul>
        ) : null}
        {hasMessage ? <p className="ingress-callout-raw">{message}</p> : null}
      </div>
    </details>
  );
}

function IngressProblemCallout({ serverId, ingress }: { serverId: string; ingress: IngressStatus }) {
  const { t, i18n } = useLingui();
  const hasLog = ingress.hasLog ?? ingress.problem === IngressProblem.NOT_RUNNING;

  if (ingress.problem === IngressProblem.PORTS_TAKEN) {
    const holders = ingress.portHolders;
    const ports = Array.from(new Set(holders.map(formatPortLabel)));
    const namedOwners = Array.from(new Set(holders.map(holderOwnerName).filter(Boolean)));
    const hasUnknown = holders.some((h) => h.unknown || !holderOwnerName(h));
    const displayOwners = hasUnknown && namedOwners.length > 0 ? [...namedOwners, t`another process`] : namedOwners;
    const portList = formatList(ports, i18n.locale);
    const ownerList = formatList(displayOwners, i18n.locale);
    const singleOwner = namedOwners[0];
    const legacyHolder = ingress.holders[0];
    const legacyHolders = formatList(ingress.holders, i18n.locale);
    const hasStructured = holders.length > 0 || ingress.holders.length > 0;

    return (
      <Callout
        className="ingress-callout"
        tone="critical"
        stacked
        title={<Trans>Another process holds this server's public ports</Trans>}
        actions={
          <>
            <RouterButtonLink
              to="/servers/$serverId/processes"
              params={{ serverId }}
              search={{ view: "connections" }}
              size="sm"
              variant="secondary"
            >
              <Trans>Show open ports</Trans>
            </RouterButtonLink>
            {hasLog ? <CaddyLogButton serverId={serverId} /> : null}
          </>
        }
      >
        {holders.length > 0 ? (
          singleOwner && namedOwners.length === 1 && !hasUnknown ? (
            <Trans>
              {singleOwner} holds {portList}, so Caddy can't start and this server's routes don't answer.
            </Trans>
          ) : displayOwners.length > 0 ? (
            <Trans>
              {ownerList} hold {portList}, so Caddy can't start and this server's routes don't answer.
            </Trans>
          ) : (
            <Trans>Another process holds {portList}, so Caddy can't start and this server's routes don't answer.</Trans>
          )
        ) : ingress.holders.length === 1 && legacyHolder ? (
          <Trans>
            {legacyHolder} holds this server's public ports, so Caddy can't start and this server's routes don't answer.
          </Trans>
        ) : ingress.holders.length > 0 ? (
          <Trans>
            {legacyHolders} hold this server's public ports, so Caddy can't start and this server's routes don't answer.
          </Trans>
        ) : ingress.message ? (
          ingress.message
        ) : (
          <Trans>
            Another process holds ports 80 or 443, so Caddy can't start and this server's routes don't answer.
          </Trans>
        )}
        {hasStructured ? <TechnicalDetails portHolders={holders} message={ingress.message} /> : null}
      </Callout>
    );
  }

  if (ingress.problem === IngressProblem.SUBNET_TAKEN) {
    const network = ingress.conflictingNetwork;
    return (
      <Callout
        className="ingress-callout"
        tone="critical"
        stacked
        title={<Trans>Another Docker network uses the ingress subnet</Trans>}
        actions={
          <>
            <RouterButtonLink
              to="/servers/$serverId/docker/networks"
              params={{ serverId }}
              size="sm"
              variant="secondary"
            >
              <Trans>Show networks</Trans>
            </RouterButtonLink>
            {hasLog ? <CaddyLogButton serverId={serverId} /> : null}
          </>
        }
      >
        {network ? (
          <Trans>
            The network {network} conflicts with Dockwell's ingress network, so this server's routes answer 503 until it
            is removed.
          </Trans>
        ) : (
          <Trans>
            Another Docker network conflicts with Dockwell's ingress network, so this server's routes answer 503 until
            it is removed.
          </Trans>
        )}
        <TechnicalDetails message={ingress.message} />
      </Callout>
    );
  }

  if (ingress.problem === IngressProblem.NOT_RUNNING) {
    return (
      <Callout
        className="ingress-callout"
        tone="warning"
        stacked
        title={<Trans>Caddy isn't running on this server</Trans>}
        actions={hasLog ? <CaddyLogButton serverId={serverId} /> : undefined}
      >
        <Trans>Its routes don't answer. The agent starts it again within a minute.</Trans>
        <TechnicalDetails message={ingress.message} />
      </Callout>
    );
  }

  return null;
}
