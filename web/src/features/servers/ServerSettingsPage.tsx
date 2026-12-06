// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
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
import { Button, Callout, Icon, type IconName, Loading, Panel, SelectField, Sheet, Skeleton, Tag } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { type FormEvent, useId, useMemo, useState } from "react";

import { dateLocale } from "../../lib/format";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useReadAgainOnceOver } from "../changes/follow";
import { ReadFailed } from "../shell/ReadFailed";
import { useServerUpdates } from "../updates/updates";
import { AgentOutdated, isAgentOutdated } from "./AgentOutdated";
import { CopyButton } from "./CopyButton";
import { EditLabelsSheet } from "./EditLabelsSheet";
import { publicAddressesOf, useNetworkWords } from "./network";
import { RenameServerSheet } from "./RenameServerSheet";
import { ServerFrame } from "./ServerFrame";
import { ServerSheetName } from "./ServerSheetName";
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
  const may = useMay();
  const words = useNetworkWords();
  const serverState = useServerState()(server);
  const now = useControlPlaneNow(30_000);
  const [open, setOpen] = useState<SheetKind>();

  const mayRename = may(ServerService.method.renameServer);
  const maySetAddress = may(ServerService.method.setServerPublicAddress);
  const mayLabels = may(ChangeService.method.planServerLabels, { install: true });
  const mayUpdates = may(UpdateService.method.getServerUpdates);
  const mayToolbox = may(ServerService.method.getHostToolbox);
  const mayFirewall = may(FirewallService.method.getServerFirewall);

  const connected = server.connection === Connection.CONNECTED;

  // Reuse what automatic update scheduling (#857) already reads via ServerFrame's
  // cached GetServerUpdates query so the server's clock isn't read twice.
  const updates = useServerUpdates(server.id, { ask: mayUpdates.allowed });
  const updatesZone = updates.data?.updates?.automatic?.serverTimeZone ?? "";
  const updatesOffset = updates.data?.updates?.automatic?.serverUtcOffsetSeconds;

  // Ask GetHostToolbox only when the user opens the time zone picker, or when
  // updates didn't report a time zone (for example on an unsupported package manager).
  const needsToolboxForRead =
    connected && mayToolbox.allowed && !updatesZone && (!mayUpdates.allowed || !updates.isPending);
  const toolbox = useQuery(
    ServerService.method.getHostToolbox,
    { serverId: server.id },
    { enabled: (open === "timeZone" && mayToolbox.allowed) || needsToolboxForRead, retry: false },
  );

  const zone = updatesZone || toolbox.data?.status?.timeZone || "";
  const clockTime = zone ? formatServerClock(now, zone, updatesOffset, i18n.locale) : "";
  const readingZone = !zone && connected && ((mayUpdates.allowed && updates.isPending) || toolbox.isPending);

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
                        <span className="server-settings-clock">{t`${clockTime} on this server`}</span>
                      ) : null}
                    </span>
                    <span className="server-settings-note">
                      <Trans>This server's clock</Trans>
                    </span>
                  </>
                ) : (
                  <>
                    <span className="server-settings-muted">
                      <Trans>Unknown</Trans>
                    </span>
                    <span className="server-settings-note">
                      <Trans>This server's clock</Trans>
                    </span>
                  </>
                )}
              </dd>
              <dd className="server-settings-action">
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() => setOpen("timeZone")}
                  disabled={timeZoneDisabled}
                  title={timeZoneTitle}
                  aria-label={t`Change time zone`}
                >
                  <Trans>Change</Trans>
                </Button>
              </dd>
            </div>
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
          loading={toolbox.isPending}
          error={toolbox.error}
          onRetry={() => void toolbox.refetch()}
          retrying={toolbox.isFetching}
          onClose={() => setOpen(undefined)}
          onChanged={() => {
            void updates.refetch();
            void toolbox.refetch();
          }}
        />
      ) : null}
    </div>
  );
}

function ServerTimeZoneSheet({
  server,
  currentZone,
  timeZones,
  loading,
  error,
  onRetry,
  retrying,
  onClose,
  onChanged,
}: {
  server: Server;
  currentZone: string;
  timeZones: readonly string[] | undefined;
  loading: boolean;
  error: unknown;
  onRetry: () => void;
  retrying: boolean;
  onClose: () => void;
  onChanged: () => void;
}) {
  const { t } = useLingui();
  const form = useId();
  const transport = useTransport();
  const changeSheet = useChangeSheet();
  const readAgain = useReadAgainOnceOver(onChanged);
  const [selected, setSelected] = useState<string>();
  const value = selected ?? (currentZone || timeZones?.[0] || "UTC");
  const options = useMemo(() => {
    const list = timeZones && timeZones.length > 0 ? timeZones : value ? [value] : ["UTC"];
    const unique = list.includes(value) ? list : [value, ...list];
    return unique.map((z) => ({ value: z, label: z }));
  }, [timeZones, value]);
  const ready = !loading && !error && Boolean(timeZones?.length) && value !== "" && value !== currentZone;

  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (!ready) return;
    onClose();
    const client = createClient(ChangeService, transport);
    changeSheet.open({
      kind: "plan",
      planningLabel: t`Checking the server`,
      make: () =>
        client.planHostToolbox({
          serverId: server.id,
          operation: { operation: { case: "timeZone", value } },
        }),
      onClose: readAgain,
    });
  };

  return (
    <Sheet
      open
      compact
      title={t`Time zone`}
      subtitle={<ServerSheetName name={server.name} />}
      onClose={onClose}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" icon="commit" type="submit" form={form} disabled={!ready}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      {isAgentOutdated(error) ? (
        <AgentOutdated server={server}>{t`This agent needs an update to change the time zone.`}</AgentOutdated>
      ) : error ? (
        <ReadFailed
          error={error}
          title={t`Dockwell can't read ${server.name}'s time zones`}
          onRetry={onRetry}
          retrying={retrying}
        />
      ) : loading ? (
        <Loading label={t`Reading time zones`} />
      ) : !timeZones?.length ? (
        <Callout tone="warning">
          <Trans>This server didn't list any installed time zones.</Trans>
        </Callout>
      ) : (
        <form id={form} onSubmit={submit}>
          <SelectField
            label={t`Time zone`}
            hint={t`Changes this server's clock.`}
            value={value}
            onChange={(event) => setSelected(event.target.value)}
            options={options}
          />
        </form>
      )}
    </Sheet>
  );
}
