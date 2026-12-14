// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  Connection,
  FirewallService,
  PublicAddressSource,
  type Server,
  ServerService,
  UpdateService,
} from "@dockwell/api";
import { Button, Icon, type IconName, Panel, Skeleton, Tag } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useMemo, useState } from "react";

import { dateLocale } from "../../lib/format";
import { useMay } from "../auth/may";
import { invalidateServerUpdates, useServerUpdates } from "../updates/updates";
import { CopyButton } from "./CopyButton";
import { EditLabelsSheet } from "./EditLabelsSheet";
import { publicAddressesOf, useNetworkWords } from "./network";
import { RenameServerSheet } from "./RenameServerSheet";
import { ServerFrame } from "./ServerFrame";
import { ServerTimeZoneSheet } from "./ServerTimeZoneSheet";
import { SetPublicAddressSheet } from "./SetPublicAddressSheet";
import { useServerState } from "./serverState";
import { useControlPlaneNow } from "./useFleet";
import "./ServerSettingsPage.css";

type SheetKind = "rename" | "address" | "labels" | "timeZone";

interface ToolLink {
  id: string;
  icon: IconName;
  title: string;
  description: string;
  to: "/servers/$serverId/toolbox" | "/servers/$serverId/firewall";
  hash: string;
}

/**
 * Formats the server's live clock time in its own IANA time zone (falling back
 * to the UTC offset reported by the agent if the browser doesn't recognize the zone).
 */
export function formatServerClock(
  nowMs: number,
  zone: string,
  offsetSeconds: number | undefined,
  locale: string,
): string {
  const loc = dateLocale(locale);
  if (zone) {
    try {
      return new Intl.DateTimeFormat(loc, {
        hour: "numeric",
        minute: "2-digit",
        timeZone: zone,
      }).format(new Date(nowMs));
    } catch {
      // Fall through to offset formatting if the browser lacks this IANA zone.
    }
  }
  if (offsetSeconds !== undefined) {
    const shifted = new Date(nowMs + offsetSeconds * 1000);
    return new Intl.DateTimeFormat(loc, {
      hour: "numeric",
      minute: "2-digit",
      timeZone: "UTC",
    }).format(shifted);
  }
  return "";
}

/**
 * One place for a server's own settings: its name, public address, labels and
 * clock time zone, followed by links into Toolbox's host tools and SSH.
 */
export function ServerSettingsPage({ serverId }: { serverId: string }) {
  return <ServerFrame id={serverId}>{(server) => <ServerSettings server={server} />}</ServerFrame>;
}

function ServerSettings({ server }: { server: Server }) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const queryClient = useQueryClient();
  const may = useMay();
  const words = useNetworkWords();
  const serverState = useServerState()(server);
  const now = useControlPlaneNow(30_000);
  const [open, setOpen] = useState<SheetKind>();
  const [toolboxAsked, setToolboxAsked] = useState(false);

  const mayRename = may(ServerService.method.renameServer);
  const maySetAddress = may(ServerService.method.setServerPublicAddress);
  const mayLabels = may(ChangeService.method.planServerLabels, { install: true });
  const mayUpdates = may(UpdateService.method.getServerUpdates);
  const mayToolbox = may(ServerService.method.getHostToolbox);
  const mayFirewall = may(FirewallService.method.getServerFirewall);

  const connected = server.connection === Connection.CONNECTED;
  // Time zone is server inventory, kept for admins (ADR 0049): leave the row out
  // when the caller can read neither updates nor toolbox.
  const canReadTimeZone = mayUpdates.allowed || mayToolbox.allowed;

  // Reuse what automatic update scheduling (#857) already reads via ServerFrame's
  // cached GetServerUpdates query so the server's clock isn't read twice.
  const updates = useServerUpdates(server.id, { ask: mayUpdates.allowed });
  const updatesZone = updates.data?.updates?.automatic?.serverTimeZone ?? "";
  const updatesOffset = updates.data?.updates?.automatic?.serverUtcOffsetSeconds;

  // Ask GetHostToolbox only when the user opens the time zone picker, after they've
  // opened it (so post-change live reads stay active), or when updates didn't report
  // a time zone (for example on an unsupported package manager).
  const needsToolboxForRead =
    connected && mayToolbox.allowed && !updatesZone && (!mayUpdates.allowed || !updates.isLoading);
  const toolboxEnabled = mayToolbox.allowed && (open === "timeZone" || toolboxAsked || needsToolboxForRead);
  const toolbox = useQuery(
    ServerService.method.getHostToolbox,
    { serverId: server.id },
    { enabled: toolboxEnabled, retry: false },
  );

  // Prefer the live HostToolbox read whenever present so a newly applied time zone
  // shows immediately even while GetServerUpdates serves its 10-minute snapshot.
  const liveZone = toolbox.data?.status?.timeZone ?? "";
  const zone = liveZone || updatesZone || "";
  const clockOffset = zone === updatesZone ? updatesOffset : undefined;
  const clockTime = zone && connected ? formatServerClock(now, zone, clockOffset, i18n.locale) : "";
  // Use isLoading (enabled and fetching), never isPending, so a disabled query never
  // leaves an endless skeleton behind.
  const readingZone = !zone && connected && ((mayUpdates.allowed && updates.isLoading) || toolbox.isLoading);

  const inv = server.inventory;
  const hostname = inv?.hostname && inv.hostname !== server.name ? inv.hostname : "";
  const knownAddresses = publicAddressesOf(server.network);
  const setByPerson = knownAddresses.find((a) => a.source === PublicAddressSource.SET_BY_PERSON);
  const labelKeys = Object.keys(server.labels).sort();

  const tools: ToolLink[] = useMemo(
    () => [
      ...(mayToolbox.allowed
        ? [
            {
              id: "swap",
              icon: "gauge" as const,
              title: t`Swap`,
              description: t`Swap files and swappiness`,
              to: "/servers/$serverId/toolbox" as const,
              hash: "swap",
            },
            {
              id: "dns",
              icon: "globe" as const,
              title: t`DNS and hosts`,
              description: t`DNS resolvers and /etc/hosts entries`,
              to: "/servers/$serverId/toolbox" as const,
              hash: "dns",
            },
          ]
        : []),
      ...(mayFirewall.allowed
        ? [
            {
              id: "ssh",
              icon: "key" as const,
              title: t`SSH`,
              description: t`SSH settings, authorized keys and sessions`,
              to: "/servers/$serverId/firewall" as const,
              hash: "ssh",
            },
          ]
        : []),
      ...(mayToolbox.allowed
        ? [
            {
              id: "identity",
              icon: "clock" as const,
              title: t`Hostname and time sync`,
              description: t`System hostname and NTP synchronization`,
              to: "/servers/$serverId/toolbox" as const,
              hash: "identity",
            },
            {
              id: "cleanup",
              icon: "trash" as const,
              title: t`Host cleanup`,
              description: t`Package cache, archived journals and rotated logs`,
              to: "/servers/$serverId/toolbox" as const,
              hash: "cleanup",
            },
            {
              id: "services",
              icon: "layers" as const,
              title: t`Background services`,
              description: t`Systemd services created in Dockwell`,
              to: "/servers/$serverId/toolbox" as const,
              hash: "services",
            },
          ]
        : []),
    ],
    [mayFirewall.allowed, mayToolbox.allowed, t],
  );

  const timeZoneDisabled = !connected || !mayToolbox.allowed;
  const timeZoneTitle = !mayToolbox.allowed ? mayToolbox.reason : !connected ? serverState.title : undefined;

  return (
    <div className="server-settings-body">
      <div className="server-settings-grid">
        <Panel title={t`Server settings`} flush>
          <dl className="server-settings-list">
            <div className="server-settings-row">
              <dt className="server-settings-term">
                <Trans>Name</Trans>
              </dt>
              <dd className="server-settings-value">
                <code>{server.name}</code>
                {hostname ? (
                  <span className="server-settings-note">
                    <Trans>
                      Hostname <code>{hostname}</code>
                    </Trans>
                  </span>
                ) : null}
              </dd>
              <dd className="server-settings-action">
                <Button variant="secondary" size="sm" onClick={() => setOpen("rename")} {...mayRename.off}>
                  <Trans>Rename</Trans>
                </Button>
              </dd>
            </div>

            <div className="server-settings-row">
              <dt className="server-settings-term">
                <Trans>Public address</Trans>
              </dt>
              <dd className="server-settings-value">
                {knownAddresses.length > 0 ? (
                  <ul className="server-settings-addresses">
                    {knownAddresses.map((address) => (
                      <li key={address.address} className="server-settings-address">
                        <span className="server-settings-address-line">
                          <code>{address.address}</code>
                          <CopyButton text={address.address} label={t`Copy ${address.address}`} />
                        </span>
                        {server.network ? (
                          <span className="server-settings-note">{words.how(address, server.network, now)}</span>
                        ) : null}
                      </li>
                    ))}
                  </ul>
                ) : (
                  <span className="server-settings-muted">
                    <Trans>Not known</Trans>
                  </span>
                )}
              </dd>
              <dd className="server-settings-action">
                <Button variant="secondary" size="sm" onClick={() => setOpen("address")} {...maySetAddress.off}>
                  {knownAddresses.length > 0 ? <Trans>Change</Trans> : <Trans>Set</Trans>}
                </Button>
              </dd>
            </div>

            <div className="server-settings-row">
              <dt className="server-settings-term">
                <Trans>Labels</Trans>
              </dt>
              <dd className="server-settings-value">
                {labelKeys.length > 0 ? (
                  <span className="server-settings-tags">
                    {labelKeys.map((key) => (
                      <Tag key={key} label={key} value={server.labels[key] || undefined} />
                    ))}
                  </span>
                ) : (
                  <span className="server-settings-muted">
                    <Trans>None</Trans>
                  </span>
                )}
              </dd>
              <dd className="server-settings-action">
                <Button variant="secondary" size="sm" onClick={() => setOpen("labels")} {...mayLabels.off}>
                  {labelKeys.length > 0 ? <Trans>Edit labels</Trans> : <Trans>Add labels</Trans>}
                </Button>
              </dd>
            </div>

            {canReadTimeZone ? (
              <div className="server-settings-row">
                <dt className="server-settings-term">
                  <Trans>Time zone</Trans>
                </dt>
                <dd className="server-settings-value">
                  {readingZone ? (
                    <Skeleton width={160} height={18} />
                  ) : zone ? (
                    <>
                      <span className="server-settings-clock-line">
                        <code>{zone}</code>
                        {clockTime ? (
                          <>
                            <span className="server-settings-muted" aria-hidden="true">
                              ·
                            </span>
                            <span className="server-settings-clock">{t`${clockTime} on this server`}</span>
                          </>
                        ) : null}
                      </span>
                      <span className="server-settings-note">
                        {connected ? <Trans>This server's clock</Trans> : t`Last known · ${serverState.title}`}
                      </span>
                    </>
                  ) : (
                    <>
                      <span className="server-settings-muted">
                        <Trans>Unknown</Trans>
                      </span>
                      <span className="server-settings-note">
                        {connected ? <Trans>Dockwell can't read it now</Trans> : serverState.title}
                      </span>
                    </>
                  )}
                </dd>
                <dd className="server-settings-action">
                  <Button
                    variant="secondary"
                    size="sm"
                    onClick={() => {
                      setToolboxAsked(true);
                      setOpen("timeZone");
                    }}
                    disabled={timeZoneDisabled}
                    title={timeZoneTitle}
                    aria-label={t`Change time zone`}
                  >
                    <Trans>Change</Trans>
                  </Button>
                </dd>
              </div>
            ) : null}
          </dl>
        </Panel>

        {tools.length > 0 ? (
          <Panel title={t`Host tools`} flush>
            <ul className="server-settings-tools">
              {tools.map((tool) => (
                <li key={tool.id}>
                  <Link to={tool.to} params={{ serverId: server.id }} hash={tool.hash} className="server-settings-tool">
                    <Icon name={tool.icon} size={16} className="server-settings-tool-icon" />
                    <span className="server-settings-tool-text">
                      <span className="server-settings-tool-title">{tool.title}</span>
                      <span className="server-settings-tool-sub">{tool.description}</span>
                    </span>
                    <Icon name="chevron-right" size={16} className="server-settings-tool-chevron" />
                  </Link>
                </li>
              ))}
            </ul>
          </Panel>
        ) : null}
      </div>

      {open === "rename" ? <RenameServerSheet server={server} onClose={() => setOpen(undefined)} /> : null}
      {open === "address" ? (
        <SetPublicAddressSheet server={server} current={setByPerson} onClose={() => setOpen(undefined)} />
      ) : null}
      {open === "labels" ? <EditLabelsSheet server={server} onClose={() => setOpen(undefined)} /> : null}
      {open === "timeZone" ? (
        <ServerTimeZoneSheet
          server={server}
          currentZone={zone}
          timeZones={toolbox.data?.status?.timeZones}
          loading={toolbox.isLoading}
          error={toolbox.error}
          onRetry={() => void toolbox.refetch()}
          retrying={toolbox.isFetching}
          onClose={() => setOpen(undefined)}
          onChanged={() => {
            void toolbox.refetch();
            invalidateServerUpdates(queryClient, transport, server.id);
          }}
        />
      ) : null}
    </div>
  );
}
