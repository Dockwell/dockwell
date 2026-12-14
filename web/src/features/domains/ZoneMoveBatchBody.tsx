// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import {
  DnsMoveDetailCode,
  DnsMovePhase,
  type TrafficDnsMoveBatch,
  type TrafficDnsMoveBatchMember,
  type TrafficDnsMoveRenewal,
  TrafficDnsMoveRenewal_Reason,
} from "@dockwell/api";
import { Button, Callout, CopyButton, cx, type Status, StatusBadge } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import type { ReactNode } from "react";

import { formatDateTime } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useNow } from "../../lib/time";
import { providerDisplayName } from "../dns/dns";
import { useDnsMoveDetail } from "../dns/moveWords";
import { ActionMenu, type MenuAction } from "../shell/ActionMenu";
import "./ZoneMoveBatchBody.css";

function isDelegationUnreadable(code: DnsMoveDetailCode): boolean {
  return (
    code === DnsMoveDetailCode.DELEGATION_NO_REPLY ||
    code === DnsMoveDetailCode.DELEGATION_SERVFAIL ||
    code === DnsMoveDetailCode.DELEGATION_NXDOMAIN ||
    code === DnsMoveDetailCode.DELEGATION_NO_NS ||
    code === DnsMoveDetailCode.DELEGATION_DISABLED ||
    code === DnsMoveDetailCode.PARENT_DELEGATION_UNAVAILABLE
  );
}

export function useFormatWaitSpan(): (readyAt: Date, now: number) => string {
  const { t } = useLingui();
  return (readyAt, now) => {
    const ms = Math.max(0, readyAt.getTime() - now);
    const totalMin = Math.max(1, Math.ceil(ms / 60_000));
    const days = Math.floor(totalMin / (24 * 60));
    const hours = Math.floor((totalMin % (24 * 60)) / 60);
    const mins = totalMin % 60;
    if (days > 0 && hours > 0) return t`${days} d ${hours} h`;
    if (days > 0) return t`${days} d`;
    if (hours > 0 && mins > 0) return t`${hours} h ${mins} min`;
    if (hours > 0) return t`${hours} h`;
    return t`${mins} min`;
  };
}

export function batchProviderLabels(
  batch: Pick<TrafficDnsMoveBatch, "fromProviderKind" | "fromProvider" | "toProviderKind" | "toProvider">,
): {
  sameKind: boolean;
  fromLabel: string;
  toLabel: string;
} {
  const sameKind = providerDisplayName(batch.fromProviderKind) === providerDisplayName(batch.toProviderKind);
  const label = (kind: string, name: string) => {
    const base = providerDisplayName(kind);
    return sameKind && name ? `${base} (${name})` : base;
  };
  return {
    sameKind,
    fromLabel: label(batch.fromProviderKind, batch.fromProvider),
    toLabel: label(batch.toProviderKind, batch.toProvider),
  };
}

/**
 * Z1, d2: Prompt the registrar switch only when every member is dual-published,
 * DNSSEC is clear, destination is readable, and no unjoined, tunnel,
 * cloud-entry, other-connection domain or multi-zone shared certificate holds
 * the zone.
 */
export function shouldShowBatchNameservers(batch: TrafficDnsMoveBatch): boolean {
  const unjoinedTotal = batch.unjoinedDomains.length + batch.hiddenUnjoined;
  const blockedTotal = batch.blockedZoneDomains.length + batch.hiddenBlockedZoneDomains;
  const multiZoneCertTotal = batch.blockedMultiZoneCertificates.length + batch.hiddenBlockedMultiZoneCertificates;
  return (
    batch.phase === DnsMovePhase.DUAL_PUBLISHED &&
    !batch.dnssecActive &&
    !batch.toUnreadable &&
    !batch.zoneRecordsUnreadable &&
    !batch.blockedByOtherConnection &&
    unjoinedTotal === 0 &&
    blockedTotal === 0 &&
    multiZoneCertTotal === 0 &&
    (batch.detailCode === DnsMoveDetailCode.UNSPECIFIED ||
      batch.detailCode === DnsMoveDetailCode.DELEGATION_OTHER ||
      batch.detailCode === DnsMoveDetailCode.DELEGATION_MIXED ||
      batch.detailCode === DnsMoveDetailCode.PARENT_DELEGATION_MISMATCH ||
      batch.detailCode === DnsMoveDetailCode.DELEGATION_NO_NS ||
      batch.detailCode === DnsMoveDetailCode.DELEGATION_NXDOMAIN) &&
    batch.expectedNameservers.length > 0
  );
}

/**
 * Localized DNS-01 certificate renewal line shared by Traffic path and the
 * Domains zone batch card (ADR 0138, section 8, parts d1 & d2).
 */
export function useRenewalReasonLine(): (renewal: TrafficDnsMoveRenewal, toLabel: string, sameKind: boolean) => string {
  const { t } = useLingui();
  return (renewal, toLabel, sameKind) => {
    const base = providerDisplayName(renewal.providerKind);
    const provider = sameKind && renewal.provider ? `${base} (${renewal.provider})` : base;
    switch (renewal.reason) {
      case TrafficDnsMoveRenewal_Reason.ON_SOURCE:
        return t`Renews through ${provider} · public DNS still points at ${provider}`;
      case TrafficDnsMoveRenewal_Reason.DELEGATED_TO_DESTINATION:
        return t`Renews through ${provider} · public DNS points at ${provider}`;
      case TrafficDnsMoveRenewal_Reason.RETURNED_TO_SOURCE:
        return t`Renews through ${provider} · public DNS moved back to ${provider}`;
      case TrafficDnsMoveRenewal_Reason.DELEGATION_UNSETTLED:
        return renewal.handedOff
          ? t`Renews through ${provider} · public DNS doesn't agree yet`
          : t`Renews through ${provider} · public DNS doesn't agree on ${toLabel} yet`;
      case TrafficDnsMoveRenewal_Reason.DELEGATION_UNAVAILABLE:
        return t`Renews through ${provider} · can't read public DNS now`;
      case TrafficDnsMoveRenewal_Reason.SWITCHED:
        return t`Renews through ${provider} · the zone moved to ${provider}`;
      case TrafficDnsMoveRenewal_Reason.CANCELLING:
        return t`Renews through ${provider} · the move was cancelled`;
      default:
        return t`Renews through ${provider}`;
    }
  };
}

export function useBatchMoveLook(): (
  batch: TrafficDnsMoveBatch,
  toLabel: string,
  now: number,
) => { status: Status; label: string } {
  const { t, i18n } = useLingui();
  const formatWait = useFormatWaitSpan();
  return (batch, toLabel, now) => {
    if (
      (batch.detailCode === DnsMoveDetailCode.DNSSEC_QUIET_WAIT ||
        batch.detailCode === DnsMoveDetailCode.DNSSEC_SWITCH_WAIT) &&
      batch.dnssecReadyAt
    ) {
      const until = timestampDate(batch.dnssecReadyAt);
      const span = formatWait(until, now);
      const at = formatDateTime(until, i18n.locale);
      const label =
        batch.detailCode === DnsMoveDetailCode.DNSSEC_SWITCH_WAIT
          ? t`Cached DS records expire in ${span} · ${at}`
          : t`DNSSEC can be turned off in ${span} · ${at}`;
      return { status: "deploying", label };
    }
    switch (batch.phase) {
      case DnsMovePhase.VERIFIED: {
        if (batch.zoneRecordsUnreadable || batch.detailCode === DnsMoveDetailCode.BATCH_ZONE_RECORDS_UNREADABLE) {
          return { status: "degraded", label: t`Can't check zone records` };
        }
        const multiZoneTotal = batch.blockedMultiZoneCertificates.length + batch.hiddenBlockedMultiZoneCertificates;
        if (multiZoneTotal > 0 || batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_MULTI_ZONE_CERT) {
          return { status: "down", label: t`Blocked by multi-zone certificate` };
        }
        const leftTotal =
          batch.unjoinedDomains.length +
          batch.hiddenUnjoined +
          batch.blockedZoneDomains.length +
          batch.hiddenBlockedZoneDomains;
        if (batch.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH || leftTotal > 0) {
          const { fromLabel } = batchProviderLabels(batch);
          return {
            status: "down",
            label:
              leftTotal > 0
                ? plural(leftTotal, {
                    one: `# domain still on ${fromLabel}`,
                    other: `# domains still on ${fromLabel}`,
                  })
                : t`Other domains still on ${fromLabel}`,
          };
        }
        if (!batch.canFinish && batch.finishReadyAt) {
          const until = timestampDate(batch.finishReadyAt);
          const span = formatWait(until, now);
          const at = formatDateTime(until, i18n.locale);
          return { status: "deploying", label: t`Ready to finish in ${span} · ${at}` };
        }
        return { status: "healthy", label: t`Ready to finish` };
      }
      case DnsMovePhase.FINISHING:
        return { status: "deploying", label: t`Finishing move` };
      case DnsMovePhase.CANCELLING:
        return { status: "deploying", label: t`Cancelling move` };
      case DnsMovePhase.RELEASING:
        return { status: "deploying", label: t`Releasing DNS management` };
      case DnsMovePhase.DELEGATED:
        return { status: "deploying", label: t`Waiting for answers at ${toLabel}` };
      case DnsMovePhase.DUAL_PUBLISHED: {
        if (batch.zoneRecordsUnreadable || batch.detailCode === DnsMoveDetailCode.BATCH_ZONE_RECORDS_UNREADABLE) {
          return { status: "degraded", label: t`Can't check zone records` };
        }
        if (batch.detailCode === DnsMoveDetailCode.DNSSEC_UNCHECKED) {
          return { status: "degraded", label: t`Can't check DNSSEC` };
        }
        if (batch.dnssecActive) {
          return { status: "degraded", label: t`Waiting for DNSSEC to turn off` };
        }
        const blockedTotal = batch.blockedZoneDomains.length + batch.hiddenBlockedZoneDomains;
        if (
          batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_TUNNEL ||
          batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_CLOUD_ENTRY ||
          batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_OTHER_CONNECTION ||
          batch.blockedByOtherConnection ||
          blockedTotal > 0
        ) {
          return {
            status: "degraded",
            label:
              blockedTotal > 0
                ? plural(blockedTotal, {
                    one: "Blocked by # domain in the zone",
                    other: "Blocked by # domains in the zone",
                  })
                : t`Blocked by another domain in the zone`,
          };
        }
        const multiZoneTotal = batch.blockedMultiZoneCertificates.length + batch.hiddenBlockedMultiZoneCertificates;
        if (multiZoneTotal > 0 || batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_MULTI_ZONE_CERT) {
          return { status: "degraded", label: t`Blocked by multi-zone certificate` };
        }
        const unjoinedTotal = batch.unjoinedDomains.length + batch.hiddenUnjoined;
        if (batch.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_DOMAINS || unjoinedTotal > 0) {
          return {
            status: "degraded",
            label:
              unjoinedTotal > 0
                ? plural(unjoinedTotal, {
                    one: "Waiting for # domain to join",
                    other: "Waiting for # domains to join",
                  })
                : t`Waiting for other domains to join`,
          };
        }
        if (isDelegationUnreadable(batch.detailCode)) {
          return { status: "degraded", label: t`Can't read delegation` };
        }
        if (batch.detailCode === DnsMoveDetailCode.DELEGATION_RETURNING) {
          return { status: "degraded", label: t`Waiting for delegation to return` };
        }
        if (batch.detailCode === DnsMoveDetailCode.DELEGATION_SPLIT) {
          return { status: "degraded", label: t`Waiting for delegation to settle` };
        }
        if (
          batch.detailCode === DnsMoveDetailCode.DELEGATION_MIXED ||
          batch.detailCode === DnsMoveDetailCode.PARENT_DELEGATION_MISMATCH
        ) {
          return { status: "degraded", label: t`Nameservers don't match` };
        }
        return { status: "deploying", label: t`Waiting for delegation` };
      }
      default:
        if (batch.toUnreadable) {
          return { status: "degraded", label: t`Can't read ${toLabel}` };
        }
        return { status: "deploying", label: t`Syncing records to ${toLabel}` };
    }
  };
}

export function useBatchMemberStatus(): (member: TrafficDnsMoveBatchMember) => { status: Status; label: string } {
  const { t } = useLingui();
  return (member) => {
    switch (member.phase) {
      case DnsMovePhase.VERIFIED:
        return member.canFinish
          ? { status: "healthy", label: t`Verified` }
          : { status: "deploying", label: t`Waiting on cache` };
      case DnsMovePhase.DELEGATED:
        return member.hasGap
          ? { status: "down", label: t`Missing answers` }
          : { status: "deploying", label: t`Checking answers` };
      case DnsMovePhase.DUAL_PUBLISHED:
        return member.hasGap
          ? { status: "down", label: t`Missing answers` }
          : { status: "healthy", label: t`Records live` };
      case DnsMovePhase.FINISHING:
        return { status: "deploying", label: t`Finishing` };
      case DnsMovePhase.CANCELLING:
        return { status: "deploying", label: t`Cancelling` };
      case DnsMovePhase.RELEASING:
        return { status: "deploying", label: t`Releasing` };
      default:
        return { status: "deploying", label: t`Syncing records` };
    }
  };
}

export function useBatchCancelBlockedNote(): (
  batch: TrafficDnsMoveBatch,
  fromLabel: string,
  toLabel: string,
  now: number,
) => string {
  const { t, i18n } = useLingui();
  const formatWait = useFormatWaitSpan();
  return (batch, fromLabel, toLabel, now) => {
    if (batch.canCancel) return "";
    const zone = batch.zone;
    if (batch.cancelBlockedCode === DnsMoveDetailCode.CANCEL_QUIET_WAIT && batch.cancelReadyAt) {
      const until = timestampDate(batch.cancelReadyAt);
      const span = formatWait(until, now);
      const at = formatDateTime(until, i18n.locale);
      return t`Cancel is available in ${span} (${at}), once cached ${toLabel} delegations expire.`;
    }
    if (
      batch.cancelBlockedCode === DnsMoveDetailCode.DELEGATION_AT_DESTINATION &&
      (batch.phase === DnsMovePhase.PLANNED ||
        batch.phase === DnsMovePhase.DUAL_PUBLISHED ||
        batch.phase === DnsMovePhase.CANCELLING)
    ) {
      return batch.phase === DnsMovePhase.CANCELLING
        ? t`Public DNS for ${zone} points to ${toLabel}. Restore ${fromLabel}'s nameservers at your registrar to finish cancelling.`
        : t`Cancel is unavailable because public DNS for ${zone} already points at ${toLabel}.`;
    }
    if (
      (batch.phase === DnsMovePhase.PLANNED ||
        batch.phase === DnsMovePhase.DUAL_PUBLISHED ||
        batch.phase === DnsMovePhase.CANCELLING) &&
      batch.cancelBlockedCode !== DnsMoveDetailCode.UNSPECIFIED &&
      batch.cancelBlockedCode !== batch.detailCode
    ) {
      return t`Cancel is unavailable until public DNS for ${zone} confirms ${fromLabel} is serving.`;
    }
    return "";
  };
}

export interface ZoneMoveBatchBodyProps {
  batch: TrafficDnsMoveBatch;
  mode: "traffic" | "domains";
  currentDomain?: string;
  isInstallAdmin: boolean;
  checking?: boolean;
  extraOpenConnections?: boolean;
  extraBeforeActions?: ReactNode;
  onSelectDomain?: (domain: string) => void;
  onJoinBatch?: () => void;
  onCheckAgain?: () => void;
  onDisableDnssec?: () => void;
  onFinish?: (releaseWithoutDelete: boolean) => void;
  onCancel?: (releaseWithoutDelete: boolean) => void;
  /** Z4: Traffic path releases ONLY the inspected member so an admin can unblock Finish. */
  onReleaseMember?: () => void;
  /** Z4: Domains batch card offers zone-wide release as a separate action. */
  onReleaseZone?: () => void;
}

/**
 * Shared body for an active zone-wide DNS provider move batch, used in both
 * Traffic path and the Domains batch card so state gating and actions never drift (Z11).
 */
export function ZoneMoveBatchBody({
  batch,
  mode,
  currentDomain,
  isInstallAdmin,
  checking = false,
  extraOpenConnections = false,
  extraBeforeActions,
  onSelectDomain,
  onJoinBatch,
  onCheckAgain,
  onDisableDnssec,
  onFinish,
  onCancel,
  onReleaseMember,
  onReleaseZone,
}: ZoneMoveBatchBodyProps) {
  const { t, i18n } = useLingui();
  const now = useNow(60_000);
  const batchMemberStatus = useBatchMemberStatus();
  const batchCancelBlockedNote = useBatchCancelBlockedNote();
  const dnsMoveDetail = useDnsMoveDetail();
  const renewalReasonLine = useRenewalReasonLine();

  const { sameKind, fromLabel, toLabel } = batchProviderLabels(batch);
  const zone = batch.zone;
  const hiddenCount = batch.hiddenMembers;
  const unjoinedTotal = batch.unjoinedDomains.length + batch.hiddenUnjoined;
  const blockedTotal = batch.blockedZoneDomains.length + batch.hiddenBlockedZoneDomains;
  const multiZoneCertTotal = batch.blockedMultiZoneCertificates.length + batch.hiddenBlockedMultiZoneCertificates;
  const certTotal = batch.certificates.length + batch.hiddenCertificates;
  const manualTotal = batch.manualZoneDomains.length + batch.hiddenManualZoneDomains;
  const showNameservers = shouldShowBatchNameservers(batch);
  const anyCertDestUnavailable = batch.certificates.some(
    (c) => c.renewal?.reason === TrafficDnsMoveRenewal_Reason.DESTINATION_UNAVAILABLE,
  );

  const finishAt =
    batch.phase === DnsMovePhase.FINISHING && batch.finishReadyAt
      ? formatDateTime(timestampDate(batch.finishReadyAt), i18n.locale)
      : undefined;

  // Avoid duplicating the generic zone-hold detail when the specific Z1/Y1/Y2/d2 hold callout is shown.
  const isHoldDetailCode =
    batch.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_DOMAINS ||
    batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_TUNNEL ||
    batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_CLOUD_ENTRY ||
    batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_OTHER_CONNECTION ||
    batch.detailCode === DnsMoveDetailCode.BATCH_ZONE_RECORDS_UNREADABLE ||
    batch.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH ||
    batch.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_MULTI_ZONE_CERT;
  const showHoldBox = blockedTotal > 0 || unjoinedTotal > 0 || multiZoneCertTotal > 0 || batch.zoneRecordsUnreadable;
  const postSwitch =
    batch.phase === DnsMovePhase.VERIFIED ||
    batch.phase === DnsMovePhase.DELEGATED ||
    batch.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH;
  const detailText =
    isHoldDetailCode && showHoldBox
      ? ""
      : dnsMoveDetail(
          batch.blockingDomain || zone,
          {
            detailCode: batch.detailCode,
            detailNameserver: batch.detailNameserver,
            detailRecordType: batch.detailRecordType,
            detailAddress: batch.detailAddress,
          },
          fromLabel,
          toLabel,
          zone,
          zone,
        );
  const cancelReason = batchCancelBlockedNote(batch, fromLabel, toLabel, now);

  const blockedVisibleList = batch.blockedZoneDomains.join(", ");
  const unjoinedVisibleList = batch.unjoinedDomains.join(", ");
  const manualVisibleList = batch.manualZoneDomains.join(", ");
  const multiZoneVisibleList = batch.blockedMultiZoneCertificates.join(", ");
  const otherConn = batch.blockedOtherConnection;
  const fromConn = batch.fromProvider || fromLabel;

  const moreActions: MenuAction[] = [];
  if (batch.canCancel && batch.canAct && (!batch.toUnreadable || isInstallAdmin) && onCancel) {
    moreActions.push({
      id: "cancel-move",
      icon: "undo",
      danger: true,
      label: batch.toUnreadable ? t`Cancel and release new records` : t`Cancel move`,
      onSelect: () => onCancel(batch.toUnreadable),
    });
  }
  if (mode === "traffic" && isInstallAdmin && onReleaseMember && currentDomain) {
    moreActions.push({
      id: "release-member",
      icon: "x",
      danger: true,
      label: t`Release DNS management for ${currentDomain}`,
      onSelect: onReleaseMember,
    });
  }
  if (mode === "domains" && isInstallAdmin && onReleaseZone) {
    moreActions.push({
      id: "release-zone",
      icon: "x",
      danger: true,
      label: t`Release DNS management for ${zone}`,
      onSelect: onReleaseZone,
    });
  }

  return (
    <div className="zone-batch-body">
      <ul
        className={cx(
          "zone-batch-members",
          mode === "domains" ? "zone-batch-members--domains" : "zone-batch-members--traffic",
        )}
        aria-label={t`Domains in ${zone} move`}
      >
        {batch.members.map((member) => {
          const mStatus = batchMemberStatus(member);
          const isCurrent = mode === "traffic" && member.domain === currentDomain;
          return (
            <li
              key={member.domain}
              className={cx("zone-batch-member", mode === "domains" && "zone-batch-member--domains")}
            >
              {isCurrent || !onSelectDomain ? (
                <span
                  className={cx("traffic-mono", isCurrent && "zone-batch-member-current")}
                  aria-current={isCurrent ? "true" : undefined}
                >
                  <code>{member.domain}</code>
                </span>
              ) : (
                <button type="button" className="zone-batch-member-link" onClick={() => onSelectDomain(member.domain)}>
                  <code>{member.domain}</code>
                </button>
              )}
              <StatusBadge status={mStatus.status} label={mStatus.label} labelIsState />
            </li>
          );
        })}
        {hiddenCount > 0 ? (
          <li
            className={cx(
              "zone-batch-member",
              "zone-batch-member--hidden",
              mode === "domains" && "zone-batch-member--domains",
            )}
          >
            {plural(hiddenCount, {
              one: "+# domain in another project",
              other: "+# domains in other projects",
            })}
          </li>
        ) : null}
      </ul>

      {certTotal > 0 ? (
        <ul className="zone-batch-certs" aria-label={t`Shared certificates in ${zone} move`}>
          {batch.certificates.map((cert) => {
            const label = cert.domains.length > 0 ? cert.domains.join(", ") : cert.name;
            const ren = cert.renewal;
            const unavailable = ren?.reason === TrafficDnsMoveRenewal_Reason.DESTINATION_UNAVAILABLE;
            return (
              <li key={cert.name} className={cx("zone-batch-cert", mode === "traffic" && "zone-batch-cert--traffic")}>
                <span className="zone-batch-cert-name">
                  <code>{label}</code>
                </span>
                {ren ? (
                  unavailable ? (
                    <div className="zone-batch-cert-error">
                      <StatusBadge status="down" label={t`Can't renew through ${toLabel}`} />
                      <p className="zone-batch-cert-renewal">
                        {ren.handedOff
                          ? isInstallAdmin
                            ? t`Public DNS points at ${toLabel}, but Dockwell can't reach it, so renewal can fail.`
                            : t`Public DNS points at ${toLabel}, but Dockwell can't reach it, so renewal can fail. An install admin can fix it under Integrations.`
                          : isInstallAdmin
                            ? t`Public DNS points at ${toLabel}, which doesn't hold ${zone} for this certificate, so renewal fails.`
                            : t`Public DNS points at ${toLabel}, which doesn't hold ${zone} for this certificate, so renewal fails. An install admin can fix it under Integrations.`}
                      </p>
                    </div>
                  ) : (
                    <p className="zone-batch-cert-renewal">{renewalReasonLine(ren, toLabel, sameKind)}</p>
                  )
                ) : null}
              </li>
            );
          })}
          {batch.hiddenCertificates > 0 ? (
            <li className="zone-batch-member zone-batch-member--hidden">
              {plural(batch.hiddenCertificates, {
                one: "+# shared certificate in another project",
                other: "+# shared certificates in other projects",
              })}
            </li>
          ) : null}
        </ul>
      ) : null}

      {showNameservers ? (
        <div className="zone-batch-ns">
          <p className="zone-batch-meta">
            <Trans>Set these nameservers for {zone} at your registrar</Trans>
          </p>
          <div className="zone-batch-ns-row">
            <ul className="zone-batch-ns-list" aria-label={t`Destination nameservers`}>
              {batch.expectedNameservers.map((ns) => (
                <li key={ns}>
                  <code>{ns}</code>
                </li>
              ))}
            </ul>
            <CopyButton
              text={batch.expectedNameservers.join("\n")}
              label={t`Copy nameservers`}
              copiedLabel={t`Nameservers copied`}
              size="sm"
            />
          </div>
          {manualTotal > 0 ? (
            <p className="zone-batch-meta">
              {batch.hiddenManualZoneDomains === 0 && batch.manualZoneDomains.length <= 4
                ? t`Copy the DNS records for manual domains in ${zone} (${manualVisibleList}) to ${toLabel} before switching nameservers.`
                : plural(manualTotal, {
                    one: `Copy the DNS records for # manual domain in ${zone} to ${toLabel} before switching nameservers.`,
                    other: `Copy the DNS records for # manual domains in ${zone} to ${toLabel} before switching nameservers.`,
                  })}
            </p>
          ) : null}
        </div>
      ) : null}

      {showHoldBox ? (
        <Callout tone={postSwitch && !batch.zoneRecordsUnreadable ? "critical" : "warning"} className="zone-batch-hold">
          <div className="zone-batch-hold-stack">
            {batch.zoneRecordsUnreadable ? (
              <p className="zone-batch-hold-text">
                {t`Dockwell couldn't read DNS receipts or shared certificates for ${zone}, so nameservers are held until the zone can be checked.`}
              </p>
            ) : null}
            {multiZoneCertTotal > 0 ? (
              <p className="zone-batch-hold-text">
                {batch.hiddenBlockedMultiZoneCertificates === 0 && batch.blockedMultiZoneCertificates.length === 1
                  ? t`Shared certificate ${multiZoneVisibleList} also covers names outside ${zone}, so it can't move with ${zone} alone. Have an install admin split ${zone}'s names into their own certificate first.`
                  : plural(multiZoneCertTotal, {
                      one: `# shared certificate in ${zone} also covers names outside ${zone}, so it can't move with ${zone} alone. Have an install admin split ${zone}'s names into their own certificate first.`,
                      other: `# shared certificates in ${zone} also cover names outside ${zone}, so they can't move with ${zone} alone. Have an install admin split ${zone}'s names into their own certificates first.`,
                    })}
              </p>
            ) : null}
            {blockedTotal > 0 ? (
              <p className="zone-batch-hold-text">
                {postSwitch
                  ? batch.blockedByOtherConnection && !batch.blockedByTunnel && !batch.blockedByCloudEntry
                    ? batch.hiddenBlockedZoneDomains === 0 && batch.blockedZoneDomains.length === 1 && otherConn
                      ? t`${blockedVisibleList} publishes through ${otherConn}, another connection to ${zone}, and doesn't resolve after ${zone} switched to ${toLabel}. Publish it through ${toLabel} or remove its route before finishing.`
                      : plural(blockedTotal, {
                          one: `# domain in ${zone} publishes through another connection to ${zone} and doesn't resolve after ${zone} switched to ${toLabel}. Publish it through ${toLabel} or remove its route before finishing.`,
                          other: `# domains in ${zone} publish through another connection to ${zone} and don't resolve after ${zone} switched to ${toLabel}. Publish them through ${toLabel} or remove their routes before finishing.`,
                        })
                    : batch.blockedByTunnel && !batch.blockedByCloudEntry && !batch.blockedByOtherConnection
                      ? batch.hiddenBlockedZoneDomains === 0 && batch.blockedZoneDomains.length === 1
                        ? t`${blockedVisibleList} uses a Cloudflare tunnel on ${fromLabel} and doesn't resolve after ${zone} switched to ${toLabel}. Move it off the tunnel and publish it through ${toLabel}, or remove its route before finishing.`
                        : plural(blockedTotal, {
                            one: `# domain in ${zone} uses a Cloudflare tunnel on ${fromLabel} and doesn't resolve after ${zone} switched to ${toLabel}. Move it off the tunnel and publish it through ${toLabel}, or remove its route before finishing.`,
                            other: `# domains in ${zone} use a Cloudflare tunnel on ${fromLabel} and don't resolve after ${zone} switched to ${toLabel}. Move them off the tunnel and publish them through ${toLabel}, or remove their routes before finishing.`,
                          })
                      : batch.blockedByCloudEntry && !batch.blockedByTunnel && !batch.blockedByOtherConnection
                        ? batch.hiddenBlockedZoneDomains === 0 && batch.blockedZoneDomains.length === 1
                          ? t`${blockedVisibleList} has a Hetzner Cloud entry change or cleanup pending on ${fromLabel} and doesn't resolve after ${zone} switched to ${toLabel}. Finish or review its Hetzner Cloud entry cleanup in Traffic path, then add it to the move or publish it through ${toLabel}, or remove its route before finishing.`
                          : plural(blockedTotal, {
                              one: `# domain in ${zone} has a Hetzner Cloud entry change or cleanup pending on ${fromLabel} and doesn't resolve after ${zone} switched to ${toLabel}. Finish or review its Hetzner Cloud entry cleanup in Traffic path, then add it to the move or publish it through ${toLabel}, or remove its route before finishing.`,
                              other: `# domains in ${zone} have Hetzner Cloud entry changes or cleanups pending on ${fromLabel} and don't resolve after ${zone} switched to ${toLabel}. Finish or review their Hetzner Cloud entry cleanups in Traffic path, then add them to the move or publish them through ${toLabel}, or remove their routes before finishing.`,
                            })
                        : plural(blockedTotal, {
                            one: `# domain in ${zone} is still on ${fromLabel} (via a tunnel, cloud entry, other connection or separate move) and doesn't resolve after ${zone} switched to ${toLabel}. Update it to publish through ${toLabel} or remove its route before finishing.`,
                            other: `# domains in ${zone} are still on ${fromLabel} (via tunnels, cloud entries, other connections or separate moves) and don't resolve after ${zone} switched to ${toLabel}. Update them to publish through ${toLabel} or remove their routes before finishing.`,
                          })
                  : batch.blockedByOtherConnection && !batch.blockedByTunnel && !batch.blockedByCloudEntry
                    ? batch.hiddenBlockedZoneDomains === 0 && batch.blockedZoneDomains.length <= 4 && otherConn
                      ? batch.blockedZoneDomains.length === 1
                        ? t`${blockedVisibleList} publishes through ${otherConn}, another connection to ${zone}. Publish it through ${fromConn} to add it to the move.`
                        : t`${blockedVisibleList} publish through ${otherConn}, another connection to ${zone}. Publish them through ${fromConn} to add them to the move.`
                      : plural(blockedTotal, {
                          one: `# domain in ${zone} publishes through another connection to ${zone}. Publish it through ${fromConn} to add it to the move.`,
                          other: `# domains in ${zone} publish through another connection to ${zone}. Publish them through ${fromConn} to add them to the move.`,
                        })
                    : batch.blockedByTunnel && !batch.blockedByCloudEntry && !batch.blockedByOtherConnection
                      ? batch.hiddenBlockedZoneDomains === 0 && batch.blockedZoneDomains.length <= 4
                        ? t`Nameserver switch is held because ${blockedVisibleList} uses a Cloudflare tunnel on ${fromLabel}. Move it off the tunnel or remove its route before switching nameservers.`
                        : plural(blockedTotal, {
                            one: `Nameserver switch is held because # domain in ${zone} uses a Cloudflare tunnel on ${fromLabel}. Move it off the tunnel or remove its route before switching nameservers.`,
                            other: `Nameserver switch is held because # domains in ${zone} use a Cloudflare tunnel on ${fromLabel}. Move them off the tunnel or remove their routes before switching nameservers.`,
                          })
                      : batch.blockedByCloudEntry && !batch.blockedByTunnel && !batch.blockedByOtherConnection
                        ? batch.hiddenBlockedZoneDomains === 0 && batch.blockedZoneDomains.length <= 4
                          ? t`Nameserver switch is held because ${blockedVisibleList} has a Hetzner Cloud entry change or cleanup pending on ${fromLabel}. Finish or review its Hetzner Cloud entry cleanup in Traffic path before switching nameservers.`
                          : plural(blockedTotal, {
                              one: `Nameserver switch is held because # domain in ${zone} has a Hetzner Cloud entry change or cleanup pending on ${fromLabel}. Finish or review its Hetzner Cloud entry cleanup in Traffic path before switching nameservers.`,
                              other: `Nameserver switch is held because # domains in ${zone} have Hetzner Cloud entry changes or cleanups pending on ${fromLabel}. Finish or review their Hetzner Cloud entry cleanups in Traffic path before switching nameservers.`,
                            })
                        : plural(blockedTotal, {
                            one: `Nameserver switch is held because # domain in ${zone} uses a tunnel, cloud entry, or another connection to ${zone}. Update or remove it before switching nameservers.`,
                            other: `Nameserver switch is held because # domains in ${zone} use a tunnel, cloud entry, or another connection to ${zone}. Update or remove them before switching nameservers.`,
                          })}
              </p>
            ) : null}
            {blockedTotal > 0 && batch.hiddenBlockedZoneDomains > 0 ? (
              <p className="zone-batch-meta">
                <Trans>
                  Ask an install admin or someone with access to the remaining projects in {zone} to update blocked
                  domains.
                </Trans>
              </p>
            ) : null}
            {unjoinedTotal > 0 ? (
              <p className="zone-batch-hold-text">
                {postSwitch
                  ? batch.hiddenUnjoined === 0 && batch.unjoinedDomains.length <= 4
                    ? t`${unjoinedVisibleList} is still on ${fromLabel} after ${zone} switched to ${toLabel}, so it doesn't resolve. Add it to this move or remove its route before finishing.`
                    : plural(unjoinedTotal, {
                        one: `# domain in ${zone} is still on ${fromLabel} after ${zone} switched to ${toLabel}, so it doesn't resolve. Add it to this move or remove its route before finishing.`,
                        other: `# domains in ${zone} are still on ${fromLabel} after ${zone} switched to ${toLabel}, so they don't resolve. Add them to this move or remove their routes before finishing.`,
                      })
                  : batch.hiddenUnjoined === 0 && batch.unjoinedDomains.length <= 4
                    ? t`Add ${unjoinedVisibleList} to this move before switching ${zone}'s nameservers.`
                    : plural(unjoinedTotal, {
                        one: `Add # more domain in ${zone} still on ${fromLabel} before switching nameservers.`,
                        other: `Add # more domains in ${zone} still on ${fromLabel} before switching nameservers.`,
                      })}
              </p>
            ) : null}
            {unjoinedTotal > batch.joinableUnjoined ? (
              <p className="zone-batch-meta">
                {batch.joinableUnjoined > 0 ? (
                  <Trans>
                    Ask an install admin or someone with access to the remaining projects in {zone} to add the rest.
                  </Trans>
                ) : (
                  <Trans>
                    Ask an install admin or someone with access to the remaining projects in {zone} to add them to this
                    move.
                  </Trans>
                )}
              </p>
            ) : null}
          </div>
        </Callout>
      ) : null}

      {finishAt ? (
        <p className="zone-batch-meta">
          <Trans>Finish is available after {finishAt}.</Trans>
        </p>
      ) : null}
      {detailText ? <p className="zone-batch-meta">{detailText}</p> : null}
      {cancelReason ? <p className="zone-batch-meta">{cancelReason}</p> : null}
      {!batch.canAct ? (
        <p className="zone-batch-meta">
          {batch.certificates.length > 0 && !isInstallAdmin ? (
            <Trans>This move includes a shared certificate. Ask an install admin to act on it.</Trans>
          ) : (
            <Trans>Ask an install admin or someone with access to every project in {zone} to act on this move.</Trans>
          )}
        </p>
      ) : null}
      {extraBeforeActions}

      <div className="zone-batch-actions">
        {(batch.toUnreadable || batch.fromUnreadable || anyCertDestUnavailable || extraOpenConnections) &&
        isInstallAdmin ? (
          <RouterButtonLink to="/settings/integrations" hash="integrations-dns" variant="secondary" size="sm">
            <Trans>Open DNS connections</Trans>
          </RouterButtonLink>
        ) : null}
        {batch.canJoin && batch.joinableUnjoined > 0 && onJoinBatch ? (
          <Button variant="secondary" size="sm" onClick={onJoinBatch}>
            {plural(batch.joinableUnjoined, { one: "Add # domain to move", other: "Add # domains to move" })}
          </Button>
        ) : null}
        {isInstallAdmin && onCheckAgain ? (
          <Button variant="secondary" size="sm" loading={checking} onClick={onCheckAgain}>
            <Trans>Check again</Trans>
          </Button>
        ) : null}
        {batch.canDisableDnssec && isInstallAdmin && onDisableDnssec ? (
          <Button variant="secondary" size="sm" onClick={onDisableDnssec}>
            <Trans>Turn off DNSSEC</Trans>
          </Button>
        ) : null}
        {batch.canFinish && batch.canAct && (!batch.fromUnreadable || isInstallAdmin) && onFinish ? (
          <Button variant="primary" size="sm" onClick={() => onFinish(batch.fromUnreadable)}>
            {batch.fromUnreadable ? <Trans>Finish and release old records</Trans> : <Trans>Finish move</Trans>}
          </Button>
        ) : null}
        {moreActions.length > 0 ? (
          <ActionMenu label={t`More actions for ${zone} move`} text={t`More`} actions={moreActions} />
        ) : null}
      </div>
    </div>
  );
}
