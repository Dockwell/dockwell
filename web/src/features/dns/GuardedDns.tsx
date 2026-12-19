// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { DomainService, StepUpAction, type TrafficEntry } from "@dockwell/api";
import { Button, Callout, CopyButton } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { sentence } from "../../lib/errors";
import { useMay } from "../auth/may";
import { withStepUpIfAsked } from "../auth/stepUp";
import { publicAddressOf } from "../servers/network";
import { useFleet } from "../servers/useFleet";

export function DnsRestoreHold({ held, refresh }: { held: boolean; refresh: () => void }) {
  const { t } = useLingui();
  const transport = useTransport();
  const may = useMay()(DomainService.method.resumeDnsWork);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState("");
  const [unreadable, setUnreadable] = useState<string[]>([]);
  const resume = async () => {
    setBusy(true);
    setFailure("");
    try {
      const client = createClient(DomainService, transport);
      const result = await withStepUpIfAsked(transport, StepUpAction.RESUME_DNS_WORK, "restore", (proof) =>
        client.resumeDnsWork({ proof }),
      );
      setUnreadable(result.unreadableZones);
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
      <Callout tone="warning" title={t`DNS work resumed`}>
        <Trans>
          Dockwell couldn't read {zones}. Changes there must wait for a successful read. Check the primary and key in
          Integrations.
        </Trans>
      </Callout>
    );
  }
  return (
    <Callout
      tone="warning"
      title={t`RFC 2136 changes are paused after the restore`}
      actions={
        may.allowed ? (
          <Button loading={busy} onClick={resume}>
            <Trans>Resume DNS work</Trans>
          </Button>
        ) : null
      }
    >
      <Trans>Stop the previous control plane before resuming DNS changes.</Trans>
      {failure ? <p>{failure}</p> : null}
    </Callout>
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
  const { t } = useLingui();
  const transport = useTransport();
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState("");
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
            >{t`Dockwell won't change the ${type} record for ${value} at ${name}. Remove it at the primary if it isn't yours, or remove ${domain} from Dockwell to leave it as it is.`}</p>
          ))}
          {failure ? <p>{failure}</p> : null}
        </Callout>
      ) : null}
      {entry.foreignRecords.map(({ name, type, value, server }) => (
        <Callout
          key={name + type + value}
          tone="warning"
          title={t`Dockwell didn't make the ${type} record for ${value} at ${name}`}
        >{t`${server} stays out of Dockwell's records. Remove the record at the primary to bring it back.`}</Callout>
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
