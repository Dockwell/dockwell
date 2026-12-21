// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  type CertificateWait,
  ChangeService,
  DomainService,
  OwnerDnsState as State,
  type TrafficPath,
  CertificateWait_Kind as WaitKind,
} from "@dockwell/api";
import { Button, CopyButton, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { sentence } from "../../lib/errors";
import { formatDateTime } from "../../lib/format";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";

export function OwnerDns({ path, refresh }: { path: TrafficPath; refresh?: (() => void) | undefined }) {
  const { t, i18n } = useLingui();
  const client = createClient(DomainService, useTransport());
  const may = useMay();
  const sheet = useChangeSheet();
  const [checking, setChecking] = useState(false);
  const [error, setError] = useState<unknown>();
  const { domain, ownerDns: dns, certificateRenewal: renewal } = path;
  if (!dns) return null;
  const admin = may(ChangeService.method.proposeChange, { install: true }).allowed;
  const edit = may(DomainService.method.planFleetDomain, { environment: path.environmentId }).allowed;
  const plan = (action: { sendCertificate: string } | { stopLeaving: string }) =>
    sheet.open({
      kind: "plan",
      make: () => client.planFleetDomain({ domain, fleet: true, ...action }),
      onClose: () => refresh?.(),
    });
  const check = async () => {
    setChecking(true);
    setError(undefined);
    try {
      await client.getTrafficPath({ domain, checkOwnerDns: true });
      refresh?.();
    } catch (err) {
      setError(err);
    } finally {
      setChecking(false);
    }
  };
  // Its automatic stop is due, and the fleet guard refuses it while no other
  // server is shown to serve the domain (ADR 0147): stopping it now is accepting
  // that outage, on the plan.
  const waits = (serverId: string) => path.refusedServerIds.includes(serverId);
  const lines = dns.records.map((r) => `${domain}. 60 IN ${r.type} ${r.address}`);
  const stale = dns.state === State.STALE;
  const missing = stale || dns.state === State.MISSING;
  const checked = dns.checkedAt ? formatDateTime(timestampDate(dns.checkedAt), i18n.locale) : "";
  const title = {
    [State.UNSPECIFIED]: t`Checking`,
    [State.NOT_YET_SEEN]: t`Not yet seen`,
    [State.GONE]: t`Gone`,
    [State.STALE]: t`Stale`,
    [State.MISSING]: t`Missing`,
    [State.MATCHES]: t`Matches`,
    [State.CANT_TELL]: t`Can't tell`,
  }[dns.state];
  return (
    <div className="owner-dns">
      <div className="traffic-actions">
        <strong>
          <Trans>You keep the records</Trans>
        </strong>
        <StatusBadge
          status={
            dns.state === State.MATCHES
              ? "healthy"
              : dns.state === State.GONE
                ? "down"
                : missing
                  ? "degraded"
                  : "unknown"
          }
          label={title}
        />
      </div>
      <div aria-live="polite">
        {dns.state === State.CANT_TELL && <Trans>Dockwell can't read {domain}'s DNS right now.</Trans>}
        {dns.state === State.GONE && (
          <Trans>DNS no longer points {domain} at any server. Visitors can't reach it.</Trans>
        )}
        {dns.state === State.NOT_YET_SEEN && <Trans>DNS doesn't point at any server yet. Set the records below.</Trans>}
        {dns.state === State.MATCHES && <Trans>DNS points at every server</Trans>}
        {stale &&
          dns.stale.map((ip) => (
            <div key={ip}>
              <Trans>
                DNS still points at {ip}, which doesn't serve {domain}. Some visitors' requests fail there.
              </Trans>
            </div>
          ))}
        {stale &&
          dns.servers.flatMap(({ name: server, failing }) =>
            failing
              .filter((ip) => dns.seen.includes(ip))
              .map((ip) => (
                <div key={ip}>
                  <Trans>
                    {server} isn't serving {domain}. Visitors sent to {ip} by DNS fail until it's back. Remove it from
                    DNS if it won't be.
                  </Trans>
                </div>
              )),
          )}
        {missing &&
          dns.missing.map((server) => (
            <div key={server}>
              <Trans>DNS doesn't point at {server} yet. Visitors reach the other servers only.</Trans>
            </div>
          ))}
      </div>
      {lines.length > 0 && (
        <>
          <ul className="traffic-list">
            {dns.records.map(({ type, address, serverId }) => (
              <li className="owner-record" key={serverId + address}>
                <code>
                  {domain} {type} 60 {address}
                </code>
                <CopyButton iconOnly text={address} label={t`Copy ${address}`} copiedLabel={t`Address copied`} />
              </li>
            ))}
          </ul>
          <div className="traffic-actions">
            <CopyButton text={lines.join("\n")} label={t`Copy records`} copiedLabel={t`Records copied`} />
          </div>
        </>
      )}
      <div className="owner-reading">
        <strong>
          <Trans>Public DNS</Trans>
        </strong>
        <span className="traffic-step-sub">{checked}</span>
        <div className="traffic-mono">{dns.seen.join(", ") || (checked ? t`No addresses` : t`No reading yet`)}</div>
        <Button size="sm" loading={checking} onClick={() => void check()}>
          <Trans>Check again</Trans>
        </Button>
        {error != null && <div role="alert">{sentence(error)}</div>}
      </div>
      {!renewal?.expiresAt && <StatusBadge status="deploying" label={t`Getting ${domain}'s certificate`} />}
      {renewal?.waitingOn && (
        <div>
          <WaitingOn domain={domain} wait={renewal.waitingOn} />
        </div>
      )}
      {renewal?.uncheckedAddresses.map((ip) => (
        <div key={ip}>
          <Trans>
            Dockwell can't check {domain} at {ip}, so a certificate renewal could fail there.
          </Trans>
        </div>
      ))}
      {dns.ipv6Unchecked && (
        <div>
          <Trans>Dockwell can't check {domain}'s IPv6 addresses, so a certificate renewal could fail there.</Trans>
        </div>
      )}
      {dns.servers.map(({ name: server, serverId, gettingReady, waitingForKey, leaving, stopsAt, addresses }) => {
        const end = stopsAt ? formatDateTime(timestampDate(stopsAt), i18n.locale) : "";
        if (!gettingReady && !waitingForKey && !leaving) return null;
        return (
          <div className="owner-reading" key={serverId}>
            {gettingReady && (
              <div>
                <Trans>{server} is getting ready</Trans>
              </div>
            )}
            {waitingForKey && (
              <>
                <div>
                  <Trans>
                    {server} is waiting for {domain}'s certificate
                  </Trans>
                </div>
                {admin && (
                  <Button size="sm" onClick={() => plan({ sendCertificate: serverId })}>
                    <Trans>Send {server} the certificate</Trans>
                  </Button>
                )}
              </>
            )}
            {leaving && (
              <>
                <div>
                  {waits(serverId)
                    ? t`${server} waits until another server is shown to serve ${domain}`
                    : end
                      ? t`${server} stops serving at ${end}`
                      : t`${server} keeps serving until its addresses leave DNS`}
                </div>
                <div className="traffic-mono">{addresses.join(", ")}</div>
                {edit && (
                  <Button size="sm" onClick={() => plan({ stopLeaving: serverId })}>
                    {waits(serverId) ? <Trans>Stop serving anyway</Trans> : <Trans>Stop serving now</Trans>}
                  </Button>
                )}
              </>
            )}
          </div>
        );
      })}
    </div>
  );
}

function WaitingOn({ domain, wait }: { domain: string; wait: CertificateWait }) {
  const { address: ip, server, kind } = wait;
  if (kind === WaitKind.UNKNOWN_ADDRESS) {
    return (
      <Trans>
        DNS points {domain} at {ip}, which isn't one of your servers. {domain}'s certificate can't be renewed while it
        does. Remove {ip} from {domain}'s DNS.
      </Trans>
    );
  }
  if (kind === WaitKind.AGENT_UNREACHABLE) {
    return (
      <Trans>
        {server} can't be reached, so {domain}'s certificate can't be renewed while DNS sends visitors to {ip}. Bring{" "}
        {server} back, or remove its address from {domain}'s DNS.
      </Trans>
    );
  }
  if (kind === WaitKind.WRONG_ANSWER) {
    return (
      <Trans>
        {server} doesn't answer the certificate check at {ip}. {domain}'s certificate can't be renewed while DNS sends
        visitors there. Remove {ip} from {domain}'s DNS, or check what answers on port 80 on {server}.
      </Trans>
    );
  }
  return null;
}
