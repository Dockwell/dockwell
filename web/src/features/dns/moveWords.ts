// SPDX-License-Identifier: AGPL-3.0-only
import { ChangeService, DnsMoveDetailCode, type TrafficDnsMove } from "@dockwell/api";
import { useLingui } from "@lingui/react/macro";

import { formatDateTime } from "../../lib/format";
import { useMay } from "../auth/may";

export function useDnsMoveDetail(): (
  domain: string,
  move: Pick<TrafficDnsMove, "detailCode" | "detailNameserver" | "detailRecordType" | "detailAddress">,
  fromLabel: string,
  toLabel: string,
  fromZone: string,
  toZone: string,
) => string {
  const { t } = useLingui();
  const mayRelease = useMay()(ChangeService.method.proposeChange, { install: true }).allowed;
  return (domain, move, fromLabel, toLabel, fromZone, toZone) => {
    const zone = toZone || fromZone || domain;
    const ns = move.detailNameserver;
    const type = move.detailRecordType;
    const addr = move.detailAddress;
    switch (move.detailCode) {
      case DnsMoveDetailCode.WAITING_FOR_SERVING_SERVER:
        return t`Waiting for an ingress server to serve ${domain}.`;
      case DnsMoveDetailCode.NO_LIVE_IPV4:
        return t`No serving server has a live public IPv4 record at ${toLabel} yet, so IPv4 visitors would get no answer once Cloudflare's proxy is removed.`;
      case DnsMoveDetailCode.DESTINATION_RECORD_MISSING:
        return type && addr
          ? t`Waiting for ${type} record ${addr} at ${toLabel}.`
          : t`Waiting for records at ${toLabel}.`;
      case DnsMoveDetailCode.DESTINATION_RECORD_HELD:
        return type && addr
          ? t`${type} record ${addr} at ${toLabel} is held until the server serves ${domain}.`
          : t`A record at ${toLabel} is held until its server serves ${domain}.`;
      case DnsMoveDetailCode.DESTINATION_UNREADABLE:
        return t`Dockwell can't read ${toLabel}'s records. Check the connection and its token.`;
      case DnsMoveDetailCode.SOURCE_UNREADABLE:
        return t`Dockwell can't read ${fromLabel}'s records. Check the connection and its token.`;
      case DnsMoveDetailCode.NO_ASSIGNED_NAMESERVERS:
        return t`${toLabel} returned no assigned nameservers for ${zone}.`;
      case DnsMoveDetailCode.DELEGATION_NO_REPLY:
        return t`The control server got no answer from public DNS resolvers on port 53, so Dockwell can't see where ${zone} is delegated. Allow outbound DNS from the control server.`;
      case DnsMoveDetailCode.DELEGATION_SERVFAIL:
        return t`Public DNS resolvers returned SERVFAIL for ${zone}, so Dockwell can't read its delegation. Check DNSSEC and nameserver settings at your registrar.`;
      case DnsMoveDetailCode.DELEGATION_NXDOMAIN:
        return t`Public DNS resolvers returned NXDOMAIN for ${zone}, so Dockwell can't read its delegation. Check the zone at your registrar.`;
      case DnsMoveDetailCode.DELEGATION_NO_NS:
        return t`Public DNS returned no NS records for ${zone}, so Dockwell can't confirm where it is delegated.`;
      case DnsMoveDetailCode.DELEGATION_DISABLED:
        return t`Public DNS delegation checks are turned off on this control plane, so Dockwell can't verify this move.`;
      case DnsMoveDetailCode.DELEGATION_SPLIT:
        return t`Public resolvers disagree on ${zone}'s nameservers while delegation updates. Wait for delegation to settle.`;
      case DnsMoveDetailCode.DELEGATION_RETURNING:
        return t`Your registrar points to ${fromLabel}. Wait for public resolvers to stop using ${toLabel}.`;
      case DnsMoveDetailCode.PARENT_DELEGATION_MISMATCH:
        return t`The nameservers served for ${zone} differ from its delegation. Check the nameservers at your registrar.`;
      case DnsMoveDetailCode.PARENT_DELEGATION_UNAVAILABLE:
        return t`The control server couldn't read the parent registry referral for ${zone}, so Dockwell can't confirm delegation. Allow outbound DNS on port 53 and check again.`;
      case DnsMoveDetailCode.DELEGATION_MIXED:
        return t`${zone} mixes nameservers from ${fromLabel} and ${toLabel}. Keep only one provider's nameservers at your registrar.`;
      case DnsMoveDetailCode.DELEGATION_OTHER:
        return t`Public DNS for ${zone} points to nameservers outside ${fromLabel} and ${toLabel}.`;
      case DnsMoveDetailCode.DNSSEC_CAN_DISABLE:
        return t`The DS record has cleared. DNSSEC can be turned off before the nameserver switch.`;
      case DnsMoveDetailCode.DNSSEC_ACTIVE: {
        const signedZone = fromZone || zone;
        return t`Remove the DS record for ${signedZone} at your registrar and wait for it to expire from caches before switching nameservers.`;
      }
      case DnsMoveDetailCode.DNSSEC_DELEGATION_AT_DESTINATION:
        return t`Public DNS for ${zone} points to ${toLabel}. DNSSEC at ${fromLabel} can only be turned off while public DNS points to ${fromLabel}.`;
      case DnsMoveDetailCode.DELEGATION_AT_SOURCE:
        return t`Public DNS for ${zone} points to ${fromLabel}. Finish becomes available after delegation returns to ${toLabel} and caches expire.`;
      case DnsMoveDetailCode.DNSSEC_UNCHECKED:
        return t`Dockwell couldn't check DS records for ${zone}. Leave the nameservers as they are and check again.`;
      case DnsMoveDetailCode.AUTH_UNREACHABLE:
        return t`${ns} didn't answer a direct lookup for ${domain} ${type}. Check again in a moment.`;
      case DnsMoveDetailCode.AUTH_DNS_ERROR:
        return t`${ns} answered with a DNS error for ${domain} ${type}. Check ${toLabel} and try again.`;
      case DnsMoveDetailCode.AUTH_NOT_AUTHORITATIVE:
        return t`${ns} didn't answer authoritatively for ${domain} ${type}. Wait for ${toLabel} to serve the zone.`;
      case DnsMoveDetailCode.AUTH_NO_RECORDS:
        return t`${ns} returned no ${type} records for ${domain} yet.`;
      case DnsMoveDetailCode.AUTH_MISSING_ADDRESS:
        return t`${ns} doesn't answer with ${type} ${addr} for ${domain} yet.`;
      case DnsMoveDetailCode.PROXIED_RECORD_MISSING:
        return type && addr
          ? t`${toLabel} is missing the proxied ${type} record ${addr} for ${domain}.`
          : t`${toLabel} is missing a proxied record for ${domain}.`;
      case DnsMoveDetailCode.FINISHING:
        return mayRelease
          ? t`Old DNS records remain for ${domain}. Open Traffic path to finish the move or release DNS management.`
          : t`Old DNS records remain for ${domain}. Finish the move in Traffic path or ask an install admin to release DNS management.`;
      case DnsMoveDetailCode.CANCELLING:
        return mayRelease
          ? t`New DNS records remain for ${domain}. Open Traffic path to cancel the move or release DNS management.`
          : t`New DNS records remain for ${domain}. Cancel the move in Traffic path or ask an install admin to release DNS management.`;
      case DnsMoveDetailCode.RELEASING:
        return mayRelease
          ? t`DNS management for ${domain} is still being released. Retry Release DNS management in Traffic path before editing the domain.`
          : t`DNS management for ${domain} is still being released. Ask an install admin to retry the release in Traffic path.`;
      case DnsMoveDetailCode.RECORD_CHANGED:
        return mayRelease
          ? t`A DNS record for ${domain} changed at ${toLabel}. Restore the serving address or choose Release DNS management in Traffic path.`
          : t`A DNS record for ${domain} changed at ${toLabel}. Restore the serving address or ask an install admin to release DNS management.`;
      case DnsMoveDetailCode.LAST_RECORD:
        return mayRelease
          ? t`This change would remove the last live ${type} record for ${domain} at ${toLabel}. Bring another server online or choose Release DNS management in Traffic path.`
          : t`This change would remove the last live ${type} record for ${domain} at ${toLabel}. Bring another server online or ask an install admin to release DNS management.`;
      case DnsMoveDetailCode.DNSSEC_SWITCH_WAIT:
        return t`Cached DS records can cause the new provider’s answers to fail DNSSEC validation.`;
      case DnsMoveDetailCode.MOVE_CHANGED:
        return t`The DNS move for ${domain} changed. Open Traffic path to see its current state.`;
      case DnsMoveDetailCode.BATCH_MEMBER_NOT_READY:
        return domain && domain !== zone
          ? t`Waiting for ${domain} before the zone move for ${zone} can continue.`
          : t`Waiting for every domain in ${zone} before the zone move can continue.`;
      case DnsMoveDetailCode.BATCH_UNJOINED_DOMAINS:
        return t`Other domains in ${zone} are still on ${fromLabel}. Add them to the move before switching nameservers.`;
      case DnsMoveDetailCode.BATCH_BLOCKED_BY_TUNNEL:
        return t`Another domain in ${zone} uses a Cloudflare tunnel, so switching nameservers would take it offline. Move it off the tunnel or remove its route first.`;
      case DnsMoveDetailCode.BATCH_BLOCKED_BY_CLOUD_ENTRY:
        return t`Another domain in ${zone} has a Hetzner Cloud entry change or cleanup pending, so switching nameservers would take it offline. Finish or review its Hetzner Cloud entry cleanup in Traffic path before switching nameservers.`;
      case DnsMoveDetailCode.BATCH_BLOCKED_BY_OTHER_CONNECTION:
        return t`Another domain in ${zone} publishes through a different connection to the same zone, so switching nameservers would take it offline. Publish it through the moving connection first.`;
      case DnsMoveDetailCode.BATCH_ZONE_RECORDS_UNREADABLE:
        return t`Dockwell couldn't read DNS receipts for ${zone}, so nameservers are held until every route in the zone can be checked.`;
      case DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH:
        return t`Another domain in ${zone} is still on ${fromLabel} after ${zone} switched to ${toLabel}, so it doesn't resolve. Add it to the move or remove its route before finishing.`;
      case DnsMoveDetailCode.BATCH_WILDCARD_REQUIRES_BATCH:
        return t`A shared wildcard certificate in ${zone} is still on ${fromLabel}, so switching nameservers outside a zone move would break its renewals. Move ${zone} as a zone batch instead.`;
      case DnsMoveDetailCode.BATCH_BLOCKED_BY_MULTI_ZONE_CERT:
        return t`A shared certificate in ${zone} also covers names outside ${zone}, so it can't move with ${zone} alone. Have an install admin split ${zone}'s names into their own certificate first.`;
      case DnsMoveDetailCode.DNSSEC_QUIET_WAIT:
      case DnsMoveDetailCode.QUIET_WAIT:
      case DnsMoveDetailCode.CANCEL_QUIET_WAIT:
      case DnsMoveDetailCode.DELEGATION_AT_DESTINATION:
      case DnsMoveDetailCode.UNSPECIFIED:
        return "";
    }
  };
}

export interface DnsMoveProblem {
  code: DnsMoveDetailCode;
  domain: string;
  zone?: string;
  batchId?: string;
  from?: string;
  to?: string;
  nameserver?: string;
  recordType?: string;
  address?: string;
  readyAt?: string;
  cancel?: boolean;
}

export function readDnsMoveProblem(raw?: string | null): DnsMoveProblem | undefined {
  if (!raw) return undefined;
  try {
    const problem = JSON.parse(raw) as DnsMoveProblem | null;
    if (typeof problem?.domain === "string" && Number.isInteger(problem.code)) return problem;
  } catch {
    return undefined;
  }
}

export function useDnsMoveRefusal() {
  const { t, i18n } = useLingui();
  const detail = useDnsMoveDetail();
  const mayRelease = useMay()(ChangeService.method.proposeChange, { install: true }).allowed;
  return (raw?: string | null): string | undefined => {
    const problem = readDnsMoveProblem(raw);
    if (!problem) return undefined;
    const { code, domain, from = "", to = "" } = problem;
    const zone = problem.zone || domain;
    if (problem.readyAt) {
      const at = formatDateTime(new Date(problem.readyAt), i18n.locale);
      if (code === DnsMoveDetailCode.DNSSEC_QUIET_WAIT) {
        return t`DNSSEC can be turned off after ${at}, once cached DS records expire.`;
      }
      return problem.cancel
        ? t`Cancel is available after ${at}, once cached ${to} delegations expire.`
        : t`Finish is available after ${at}, once cached ${from} delegations expire.`;
    }
    if (code === DnsMoveDetailCode.DELEGATION_AT_DESTINATION) {
      return mayRelease
        ? t`Public DNS for ${zone} points at ${to}. Restore ${from}'s nameservers at your registrar to cancel, or choose Release DNS management in Traffic path.`
        : t`Public DNS for ${zone} points at ${to}. Restore ${from}'s nameservers at your registrar to cancel, or ask an install admin to release DNS management.`;
    }
    if (code === DnsMoveDetailCode.BATCH_MEMBER_NOT_READY) {
      return problem.cancel
        ? t`Every domain in ${zone}'s zone move cancels together. Cancel the zone move from Traffic path or Domains.`
        : t`Every domain in ${zone}'s zone move finishes together. Finish the zone move from Traffic path or Domains once every domain verifies.`;
    }
    return (
      detail(
        domain,
        {
          detailCode: code,
          detailNameserver: problem.nameserver ?? "",
          detailRecordType: problem.recordType ?? "",
          detailAddress: problem.address ?? "",
        },
        from,
        to,
        zone,
        zone,
      ) ||
      (problem.cancel
        ? t`Dockwell can't confirm that ${from} is serving ${zone}. Check delegation in Traffic path before cancelling.`
        : t`Dockwell can't verify ${zone} at ${to} yet. Check the move in Traffic path before finishing.`)
    );
  };
}
