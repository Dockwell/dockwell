// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { DomainService, StepUpAction, type TrafficEntry } from "@dockwell/api";
import { Button, Callout, CopyButton, Switch } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { sentence } from "../../lib/errors";
import { formatDateTime } from "../../lib/format";
import { useMay } from "../auth/may";
import { withStepUpIfAsked } from "../auth/stepUp";
import { publicAddressOf } from "../servers/network";
import { providerTitle, useCloudReview } from "../servers/ProvisionServer";
import { useFleet } from "../servers/useFleet";
import { providerDisplayName, useDnsProviders } from "./dns";
import "./GuardedDns.css";

/** The anchor of the restore hold's card on Integrations, which Servers links to. */
export const PROVIDER_HOLD = "provider-hold";

/**
 * The one hold a restore puts on provider work (ADR 0143, ADR 0146, #1296): DNS
 * changes at every DNS provider and server deletions at cloud providers wait
 * until an install admin stops the previous control plane and resumes it, with
 * a passkey. It lists what waits, by kind.
 */
export function ProviderRestoreHold({ held, refresh }: { held: boolean; refresh: () => void }) {
  const { t } = useLingui();
  const transport = useTransport();
  const may = useMay()(DomainService.method.resumeDnsWork);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState("");
  const [unreadable, setUnreadable] = useState<string[]>([]);
  const dns = useDnsProviders(held);
  const deletions = [
    { provider: "digitalocean", review: useCloudReview("digitalocean", held) },
    { provider: "vultr", review: useCloudReview("vultr", held) },
  ];
  const resume = async () => {
    setBusy(true);
    setFailure("");
    try {
      const client = createClient(DomainService, transport);
      const result = await withStepUpIfAsked(transport, StepUpAction.RESUME_DNS_WORK, "restore", (proof) =>
        client.resumeDnsWork({ proof }),
      );
      setUnreadable(result.unreadableZones);
      for (const { review } of deletions) void review.refetch();
      refresh();
    } catch (e) {
      setFailure(sentence(e));
    } finally {
      setBusy(false);
    }
  };
  if (!held) {
    if (!unreadable.length) return null;
    const zones = unreadable.join(", ");
    return (
      <Callout tone="warning" title={t`Provider work resumed`}>
        <Trans>
          Dockwell couldn't read {zones}. Changes there must wait for a successful read. Check the provider and its
          credentials in Integrations.
        </Trans>
      </Callout>
    );
  }
  const providers = dns.data?.providers.length ?? 0;
  const entries = deletions.flatMap(({ review }) => review.data?.entries ?? []);
  const waiting = deletions.flatMap(({ provider, review }) => {
    const count = (review.data?.unresolved ?? []).reduce((n, u) => n + (u.domain ? 0 : u.deleting.length), 0);
    return count > 0 ? [{ provider, count }] : [];
  });
  return (
    <div id={PROVIDER_HOLD}>
      <Callout
        tone="warning"
        title={t`Provider work is paused after the restore`}
        actions={
          may.allowed ? (
            <Button loading={busy} onClick={resume}>
              <Trans>Resume provider work</Trans>
            </Button>
          ) : null
        }
      >
        {providers > 0 || waiting.length > 0 || entries.length > 0 ? (
          <ul className="provider-hold-list" aria-label={t`What waits`}>
            {providers > 0 ? (
              <li>{plural(providers, { one: "DNS changes at # provider", other: "DNS changes at # providers" })}</li>
            ) : null}
            {entries.map(({ name }) => (
              <li key={name}>{t`Reserved IP for ${name} at DigitalOcean`}</li>
            ))}
            {waiting.map(({ provider, count }) => {
              const title = providerTitle(provider);
              return (
                <li key={provider}>
                  {plural(count, { one: `# server deletion at ${title}`, other: `# server deletions at ${title}` })}
                </li>
              );
            })}
          </ul>
        ) : null}
        <Trans>Stop the previous control plane, then resume.</Trans>
        {failure ? <p>{failure}</p> : null}
      </Callout>
    </div>
  );
}

export function GuardedIssues({
  entry,
  domain,
  refresh,
  canCheck,
}: {
  entry: TrafficEntry;
  domain: string;
  refresh: () => void;
  canCheck: boolean;
}) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState("");
  const provider = providerDisplayName(entry.providerKind);
  const where = entry.providerKind === "rfc2136" ? t`the primary` : provider;
  const zone = entry.zone || domain;
  const floor = entry.ttlFloor;
  const span =
    floor >= 3600 && floor % 3600 === 0
      ? floor === 3600
        ? t`an hour`
        : t`${floor / 3600} hours`
      : t`${Math.ceil(floor / 60)} minutes`;
  const budgetAt = entry.budgetUntil ? formatDateTime(timestampDate(entry.budgetUntil), i18n.locale) : "";
  const check = async () => {
    setBusy(true);
    setFailure("");
    try {
      await createClient(DomainService, transport).getTrafficPath({ domain, checkGuardedDns: true });
      refresh();
    } catch (e) {
      setFailure(sentence(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      {budgetAt ? (
        <Callout tone="warning" title={t`${provider}'s request budget for this account is spent`}>
          {t`Dockwell checks ${zone}'s records again at ${budgetAt}.`}
        </Callout>
      ) : null}
      {floor > 0 ? (
        <Callout tone="info" title={t`${provider} keeps ${zone}'s records for at least ${floor} s`}>
          {t`A server that fails can stay in some visitors' DNS for up to ${span}; ask ${provider} to lower the minimum TTL.`}
        </Callout>
      ) : null}
      {entry.unsureRecords.length > 0 ? (
        <Callout
          tone="warning"
          title={t`Dockwell can't confirm which records it made`}
          actions={
            canCheck ? (
              <Button loading={busy} onClick={check}>
                <Trans>Check again</Trans>
              </Button>
            ) : null
          }
        >
          {entry.unsureRecords.map(({ name, type, value }) => (
            <p
              key={name + type + value}
            >{t`Dockwell won't change the ${type} record for ${value} at ${name}. Remove it at ${where} if it isn't yours, or remove ${domain} from Dockwell to leave it as it is.`}</p>
          ))}
          {failure ? <p>{failure}</p> : null}
        </Callout>
      ) : null}
      {entry.foreignRecords.map(({ name, type, value, server }) => (
        <Callout
          key={name + type + value}
          tone="warning"
          title={t`Dockwell didn't make the ${type} record for ${value} at ${name}`}
        >{t`${server} stays out of Dockwell's records. Remove the record at ${where} to bring it back.`}</Callout>
      ))}
    </>
  );
}

export function Policies({ zones, keyName }: { zones: string[]; keyName: string }) {
  const { t } = useLingui();
  const fleet = useFleet();
  const control = fleet.status === "connecting" ? undefined : fleet.servers.find((s) => s.controlServer);
  const address = control && publicAddressOf(control);
  const key = keyName.replace(/\.$/, "");
  if (!/^[a-zA-Z0-9_.-]+$/.test(key) || !zones.length || zones.some((z) => !/^[a-zA-Z0-9.-]+$/.test(z))) return null;
  const bind = zones.map((z) => `// ${z}\nupdate-policy { grant ${key}. subdomain ${z}. A AAAA TXT; };`).join("\n");
  const knot = `acl:\n  - id: dockwell\n    key: ${key}.\n    action: update\n    update-type: [A, AAAA, TXT]\nzone:\n${zones.map((z) => `  - domain: ${z}.\n    acl: dockwell`).join("\n")}`;
  const pdns = [
    "# pdns.conf",
    "dnsupdate=yes",
    `allow-dnsupdate-from=${address || "192.0.2.1"}`,
    "",
    "# Shell",
    ...zones.map((z) => `pdnsutil set-meta ${z} TSIG-ALLOW-DNSUPDATE ${key}`),
  ].join("\n");
  return (
    <>
      <p className="dns-sheet-said">
        <Trans>These BIND and Knot policies allow adding and deleting A, AAAA and TXT records.</Trans>
      </p>
      <div className="dns-sheet-status">
        <CopyButton text={bind} label={t`Copy BIND policy`} copiedLabel={t`Copied`} />
        <CopyButton text={knot} label={t`Copy Knot ACL`} copiedLabel={t`Copied`} />
        <CopyButton text={pdns} label={t`Copy PowerDNS policy`} copiedLabel={t`Copied`} />
      </div>
      <p className="dns-sheet-said">
        <Trans>PowerDNS can't restrict a key by record type.</Trans>
        {!address ? (
          <>
            {" "}
            <Trans>Replace 192.0.2.1 with the control server's address in pdns.conf.</Trans>
          </>
        ) : null}
      </p>
    </>
  );
}

export function route53Policy(ids: string[], list: boolean) {
  if (!ids.length || ids.some((id) => !/^Z[A-Z0-9]{1,31}$/.test(id))) return "";
  const Resource = ids.map((id) => `arn:aws:route53:::hostedzone/${id}`);
  return JSON.stringify(
    {
      Version: "2012-10-17",
      Statement: [
        { Effect: "Allow", Action: ["route53:GetHostedZone", "route53:ListResourceRecordSets"], Resource },
        {
          Effect: "Allow",
          Action: "route53:ChangeResourceRecordSets",
          Resource,
          Condition: {
            "ForAllValues:StringEquals": { "route53:ChangeResourceRecordSetsRecordTypes": ["A", "AAAA", "TXT"] },
          },
        },
        ...(list ? [{ Effect: "Allow", Action: "route53:ListHostedZones", Resource: "*" }] : []),
      ],
    },
    null,
    2,
  );
}

export function Route53Policy({ ids }: { ids: string[] }) {
  const { t } = useLingui();
  const [list, setList] = useState(false);
  const policy = route53Policy(ids, list);
  if (!policy) return null;
  return (
    <>
      <Switch checked={list} onChange={setList} label={t`Allow listing all hosted zones`} />
      <div className="dns-sheet-status">
        <CopyButton text={policy} label={t`Copy IAM policy`} copiedLabel={t`Copied`} />
      </div>
    </>
  );
}
