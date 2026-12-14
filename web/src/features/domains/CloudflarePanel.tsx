// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { createConnectQueryKey, useTransport } from "@connectrpc/connect-query";
import {
  Capability,
  CapabilityState,
  type CheckDnsProviderResponse,
  type DnsProviderInfo,
  DomainService,
} from "@dockwell/api";
import { Button, Panel, StatusBadge } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";
import { useQueryClient } from "@tanstack/react-query";
import { type ReactNode, useMemo, useState } from "react";

import { sentence } from "../../lib/errors";
import { useNow, useTimeWords } from "../../lib/time";
import { StateLine } from "../apps/DomainStep";
import { useMay } from "../auth/may";
import { DnsProviderSheet } from "../dns/DnsProviderSheet";
import { CLOUDFLARE_TOKENS, providerCardName } from "../dns/dns";

/**
 * Each connected DNS provider beside the list, as Domains-List draws it (#820,
 * ADR 0136): its zones, how many records Dockwell keeps there and when it last
 * read them, with Sync now and Replace token. Below an admin, its name and zones
 * alone, as the list is trimmed to them.
 */
export function CloudflarePanels({ providers }: { providers: readonly DnsProviderInfo[] }) {
  if (providers.length === 0) return null;
  const counts = new Map<string, number>();
  for (const p of providers) {
    const kind = p.provider || "cloudflare";
    counts.set(kind, (counts.get(kind) ?? 0) + 1);
  }
  return (
    <>
      {providers.map((p) => {
        const kind = p.provider || "cloudflare";
        return <CloudflarePanel key={p.id} provider={p} all={providers} several={(counts.get(kind) ?? 0) > 1} />;
      })}
    </>
  );
}

function CloudflarePanel({
  provider: listed,
  all,
  several,
}: {
  provider: DnsProviderInfo;
  all: readonly DnsProviderInfo[];
  several: boolean;
}) {
  const { t } = useLingui();
  const time = useTimeWords();
  const now = useNow(30_000);
  const may = useMay();
  const maySync = may(DomainService.method.syncDnsProvider).allowed;
  const mayCheck = may(DomainService.method.checkDnsProvider).allowed;
  const transport = useTransport();
  const client = useMemo(() => createClient(DomainService, transport), [transport]);
  const queryClient = useQueryClient();
  const [synced, setSynced] = useState<DnsProviderInfo>();
  const [rights, setRights] = useState<CheckDnsProviderResponse>();
  const [syncing, setSyncing] = useState(false);
  const [failure, setFailure] = useState<string>();
  const [replacing, setReplacing] = useState(false);
  // What the last Sync said, until the list says of a later read.
  const readMs = (info: DnsProviderInfo | undefined) => (info?.readAt ? timestampDate(info.readAt).getTime() : -1);
  const p = synced && readMs(synced) > readMs(listed) ? synced : listed;
  const admin = maySync;

  const sync = async () => {
    setSyncing(true);
    setFailure(undefined);
    try {
      const [read, checked] = await Promise.all([
        client.syncDnsProvider({ id: p.id }),
        // The token's rights, read once a person asks, as each check is on Activity.
        mayCheck ? client.checkDnsProvider({ name: p.name }).catch(() => undefined) : Promise.resolve(undefined),
      ]);
      setSynced(read.provider);
      if (checked) setRights(checked);
      // What the read marked shows on the list: a domain gone, or back.
      void queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: DomainService.method.listDnsProviders, cardinality: "finite" }),
      });
      void queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: DomainService.method.listDomains, cardinality: "finite" }),
      });
    } catch (err) {
      setFailure(sentence(err));
    } finally {
      setSyncing(false);
    }
  };

  const zones = p.zones.join(", ");
  const name = p.name;
  const cardTitle = providerCardName(p.provider);
  const isHetzner = p.provider === "hetzner";
  const hasSecondTunnel = !isHetzner && p.tunnelApiTokenSet;
  const facts: [string, ReactNode][] = [[p.zones.length > 1 ? t`Zones` : t`Zone`, <code key="zones">{zones}</code>]];
  if (admin) {
    const records = p.managedRecords;
    facts.push([t`Records`, records === 0 ? t`None yet` : t`${records} managed by Dockwell`]);
    facts.push([t`API token`, <TokenWords key="token" provider={p} rights={rights} />]);
    if (hasSecondTunnel) {
      facts.push([t`Tunnels token`, <TunnelTokenWords key="tunnel-token" rights={rights} />]);
    }
    const readAt = p.readAt ? timestampDate(p.readAt) : undefined;
    facts.push([t`Last sync`, readAt ? time.ago(readAt, now) : t`Not read yet`]);
  }
  const mainMakes = Boolean(rights?.mainTokenMakesTokens || (rights?.makesTokens && !rights?.tunnelTokenMakesTokens));
  const tunnelMakes = Boolean(rights?.tunnelTokenMakesTokens);
  const narrowUrl =
    hasSecondTunnel && tunnelMakes && !mainMakes
      ? rights?.tunnelTokenUrl ||
        rights?.capabilities.find((c) => c.capability === Capability.TUNNELS && c.fixUrl)?.fixUrl ||
        rights?.tokenUrl ||
        CLOUDFLARE_TOKENS
      : rights?.tokenUrl || rights?.capabilities.find((c) => c.fixUrl)?.fixUrl || CLOUDFLARE_TOKENS;
  return (
    <Panel
      className="domains-cloudflare"
      title={several ? `${cardTitle} · ${name}` : cardTitle}
      actions={<StatusBadge status="healthy" label={t`Connected`} />}
    >
      <dl className="domains-facts">
        {facts.map(([term, value]) => (
          <div key={term}>
            <dt>{term}</dt>
            <dd>{value}</dd>
          </div>
        ))}
      </dl>
      {failure ? <StateLine status="degraded">{failure}</StateLine> : null}
      {rights?.makesTokens ? (
        <StateLine
          status="degraded"
          action={
            <a className="domain-step-act" href={narrowUrl} target="_blank" rel="noreferrer">
              {t`Make a narrower one`}
            </a>
          }
        >
          {hasSecondTunnel && mainMakes && tunnelMakes
            ? t`Both tokens can make other tokens`
            : hasSecondTunnel && tunnelMakes
              ? t`The tunnels' token can make other tokens`
              : hasSecondTunnel
                ? t`The main token can make other tokens`
                : t`This token can make other tokens`}
        </StateLine>
      ) : null}
      {admin ? (
        <div className="domains-cloudflare-actions">
          <Button size="sm" icon="refresh" loading={syncing} onClick={() => void sync()}>
            {t`Sync now`}
          </Button>
          <Button size="sm" variant="ghost" onClick={() => setReplacing(true)}>
            {t`Replace token`}
          </Button>
        </div>
      ) : null}
      {replacing ? <DnsProviderSheet existing={all} editing={p} onClose={() => setReplacing(false)} /> : null}
    </Panel>
  );
}

/**
 * What the main token may do: as checked, once Sync now has; until then, what's
 * known without asking Cloudflare, as each check of a saved token is on Activity.
 */
function TokenWords({ provider, rights }: { provider: DnsProviderInfo; rights: CheckDnsProviderResponse | undefined }) {
  const { t } = useLingui();
  const isHetzner = provider.provider === "hetzner";
  const hasSecondTunnel = !isHetzner && provider.tunnelApiTokenSet;
  const zones = provider.zones.length;
  if (!rights) {
    const dns = zones === 1 ? t`Edits DNS in its zone` : t`Edits DNS in ${zones} zones`;
    if (isHetzner && provider.useCloudProject) return <>{t`${dns}, via Hetzner Cloud`}</>;
    return <>{dns}</>;
  }
  const cap = (c: Capability) => rights.capabilities.find((x) => x.capability === c);
  const dnsCap = cap(Capability.DNS);
  const tunCap = cap(Capability.TUNNELS);
  const ownCap = cap(Capability.OWN_RIGHTS);
  const dns = dnsCap?.state === CapabilityState.HAS ? t`Edits DNS` : t`Can't edit DNS`;
  if (isHetzner) return <>{provider.useCloudProject ? t`${dns}, via Hetzner Cloud` : dns}</>;
  if (hasSecondTunnel) {
    const mainFixUrl =
      (dnsCap?.state !== CapabilityState.HAS ? dnsCap?.fixUrl : undefined) ||
      (ownCap?.state !== CapabilityState.HAS ? ownCap?.fixUrl : undefined);
    return (
      <>
        {dns}
        {mainFixUrl ? (
          <>
            {" · "}
            <a className="domain-step-act" href={mainFixUrl} target="_blank" rel="noreferrer">
              {t`Add it to this token`}
            </a>
          </>
        ) : null}
      </>
    );
  }
  const fixUrl =
    (tunCap?.state !== CapabilityState.HAS ? tunCap?.fixUrl : undefined) ||
    (ownCap?.state !== CapabilityState.HAS ? ownCap?.fixUrl : undefined) ||
    (dnsCap?.state !== CapabilityState.HAS ? dnsCap?.fixUrl : undefined);
  const words =
    tunCap?.state === CapabilityState.HAS
      ? t`${dns}, publishes through tunnels`
      : tunCap?.state === CapabilityState.LACKS
        ? t`${dns}, lacks Cloudflare Tunnel edit`
        : tunCap?.state === CapabilityState.UNKNOWN
          ? t`${dns}, can't check tunnels`
          : t`${dns}, no tunnels`;
  return (
    <>
      {words}
      {fixUrl ? (
        <>
          {" · "}
          <a className="domain-step-act" href={fixUrl} target="_blank" rel="noreferrer">
            {t`Add it to this token`}
          </a>
        </>
      ) : null}
    </>
  );
}

/** What the second tunnels token may do, shown on its own row with its own fix link. */
function TunnelTokenWords({ rights }: { rights: CheckDnsProviderResponse | undefined }) {
  const { t } = useLingui();
  if (!rights) return <>{t`Used for tunnels`}</>;
  const tunCap = rights.capabilities.find((x) => x.capability === Capability.TUNNELS);
  if (tunCap?.state === CapabilityState.HAS) return <>{t`Publishes through tunnels`}</>;
  const fixUrl = tunCap?.fixUrl || rights.tunnelTokenUrl;
  const words =
    tunCap?.state === CapabilityState.LACKS
      ? rights.tunnelTokenVerified
        ? t`Lacks Cloudflare Tunnel edit`
        : t`Wrong or revoked`
      : tunCap?.state === CapabilityState.UNKNOWN
        ? rights.tunnelTokenVerified
          ? t`Can't check edit rights`
          : t`Couldn't verify at Cloudflare`
        : t`Used for tunnels`;
  return (
    <>
      {words}
      {fixUrl && (tunCap?.state === CapabilityState.LACKS || rights.tunnelTokenVerified) ? (
        <>
          {" · "}
          <a className="domain-step-act" href={fixUrl} target="_blank" rel="noreferrer">
            {tunCap?.state === CapabilityState.LACKS && !rights.tunnelTokenVerified
              ? t`Open Cloudflare tokens`
              : t`Add it to this token`}
          </a>
        </>
      ) : null}
    </>
  );
}
