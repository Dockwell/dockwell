// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import {
  type AlertDelivery,
  type AlertDeliveryOutcome,
  AlertDeliveryOutcome_Code as Code,
  AlertDeliveryOutcome_Reason as Reason,
} from "@dockwell/api";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";

import { formatDateTime } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useControlPlaneNow } from "../servers/useFleet";
import { deliveryOutcome } from "./deliveryOutcome";
import { deliveryState } from "./deliveryState";

function DeliveryReason({ reason }: { reason: Reason }) {
  const { t } = useLingui();
  switch (reason) {
    case Reason.CONNECTION_NOT_MAIL:
      return t`This connection isn't a mail server. Pick an SMTP connection for this channel.`;
    case Reason.MAIL_TRANSPORT:
      return (
        <Trans>
          The connection can't send alert email with these settings. Check the mail server address. Enable{" "}
          <code>TLS</code> or <code>STARTTLS</code> if the connection signs in or sends outside this private network.
        </Trans>
      );
    case Reason.CONNECTION_SHARED:
      return t`Sharing is turned on for this mail connection. Add a dedicated mail connection for alerts or turn off sharing on this one.`;
    case Reason.CONNECTION_USED_BY_APP:
      return t`An app uses this mail connection. Add a separate mail connection for alerts.`;
    case Reason.APP_HOLDS_PASSWORD:
      return t`An app holds the password for this mail connection. Save a password made for alerts alone and revoke the app's old password at your mail provider.`;
    case Reason.CONNECTION_UNREADABLE:
      return t`Dockwell couldn't read the mail connection. Open it and check that its settings are available.`;
    case Reason.CHANNEL_UNREADABLE:
      return t`Dockwell couldn't read the alert channel. Open it and check that its settings are available.`;
    case Reason.ADDRESS_METADATA:
      return t`The address belongs to a cloud metadata service. Use the receiver's domain or address.`;
    case Reason.ADDRESS_LINK_LOCAL:
      return t`The receiver's address is link-local. Use a domain or an address this server can route to.`;
    case Reason.ADDRESS_MULTICAST:
      return t`The receiver's address is multicast. Use the domain or address of a single receiver.`;
    case Reason.ADDRESS_UNSPECIFIED:
      return t`The receiver's address is unspecified. Enter its domain or address.`;
    case Reason.ADDRESS_BROADCAST:
      return t`The receiver's address is a broadcast address. Use the domain or address of a single receiver.`;
    case Reason.ADDRESS_RESERVED:
      return t`The receiver's address is reserved. Use its domain or the server's public or private address.`;
    case Reason.ADDRESS_THIS_SERVER:
      return t`The receiver's address belongs to this server. Use an address on another server.`;
    case Reason.ADDRESS_PRIVATE:
      return t`The receiver is on a private network this channel can't use. Use a reachable address.`;
    case Reason.ADDRESS_REQUIRES_TLS:
      return (
        <Trans>
          The receiver is on the internet. Use <code>TLS</code> to send to it.
        </Trans>
      );
    case Reason.ADDRESS_FLEET_NETWORK:
      return t`The receiver is on the fleet's private network. Use its domain or an address on this server's own network.`;
    case Reason.WAIT_RATE_LIMIT:
      return t`Dockwell will send when the receiver's rate limit clears.`;
    case Reason.WAIT_CHANNEL_BUSY:
      return t`Dockwell is sending through this channel. It sends one message at a time.`;
    default:
      return null;
  }
}

function PendingSentence({ outcome }: { outcome: AlertDeliveryOutcome }) {
  const { t, i18n } = useLingui();
  const now = useControlPlaneNow();
  const retryAt = outcome.retryAt && timestampDate(outcome.retryAt);
  if (retryAt && retryAt.getTime() > now) {
    const at = formatDateTime(retryAt, i18n.locale);
    return outcome.lastAttempt ? t`Dockwell will try again at ${at}.` : t`Dockwell will send at ${at}.`;
  }
  if (outcome.reason === Reason.WAIT_RATE_LIMIT || outcome.reason === Reason.WAIT_CHANNEL_BUSY) {
    return <DeliveryReason reason={outcome.reason} />;
  }
  return outcome.lastAttempt ? t`Dockwell will try again.` : t`The message is waiting to be sent.`;
}

function DeliverySentence({ outcome }: { outcome: AlertDeliveryOutcome }) {
  const { t, i18n } = useLingui();
  const { attempts, connection } = outcome;
  if (outcome.code === Code.PENDING) return <PendingSentence outcome={outcome} />;
  if (Reason[outcome.reason] !== undefined && outcome.reason !== Reason.UNSPECIFIED) {
    return <DeliveryReason reason={outcome.reason} />;
  }
  const status = outcome.status ? (i18n.locale === "zh-CN" ? `（${outcome.status}）` : ` (${outcome.status})`) : "";
  switch (outcome.code) {
    case Code.SENT:
      return t`The receiver accepted the message${status}.`;
    case Code.RESOLVED_BEFORE_SEND:
      return t`The alert resolved before this message could go out.`;
    case Code.CHANNEL_REMOVED:
      return t`The channel was removed before this message could go out.`;
    case Code.UNREACHABLE:
      return t`Dockwell couldn't reach the receiver. Check its address and whether it's online.`;
    case Code.RECEIVER_REFUSED:
      return t`The receiver refused the message${status}. Check the receiver's settings.`;
    case Code.SIGN_IN_REFUSED:
      return connection ? (
        <Trans>
          The mail server refused sign-in for <code>{connection}</code>
          {status}. Check its user and password.
        </Trans>
      ) : (
        t`The mail server refused sign-in${status}. Check the channel's user and password.`
      );
    case Code.TIMED_OUT:
      return t`The receiver didn't answer in time. Check whether it's online.`;
    case Code.GAVE_UP:
      return attempts
        ? plural(attempts, {
            one: "Dockwell stopped trying after # attempt.",
            other: "Dockwell stopped trying after # attempts.",
          })
        : t`Dockwell stopped trying to send this message.`;
    case Code.RATE_LIMITED:
      return t`The receiver rate limited this delivery${status}.`;
    case Code.ADDRESS_BLOCKED:
      return t`Dockwell blocked the receiver's address. Check where the channel sends.`;
    case Code.TLS_CERTIFICATE_INVALID:
      return (
        <Trans>
          The receiver's <code>TLS</code> certificate couldn't be verified. Check its certificate and server name.
        </Trans>
      );
    case Code.STARTTLS_UNAVAILABLE:
      return (
        <Trans>
          The mail server didn't offer <code>STARTTLS</code>. Use <code>TLS</code> or a server that offers{" "}
          <code>STARTTLS</code>.
        </Trans>
      );
    case Code.SIGN_IN_REQUIRES_TLS:
      return (
        <Trans>
          Dockwell sends a password only over <code>TLS</code>, so it sent nothing. Turn on <code>TLS</code> or{" "}
          <code>STARTTLS</code>.
        </Trans>
      );
    case Code.SIGN_IN_UNAVAILABLE:
      return connection ? (
        <Trans>
          The mail server didn't offer sign-in. Pick a mail connection other than <code>{connection}</code> that
          supports it.
        </Trans>
      ) : (
        t`The mail server didn't offer sign-in. Clear the channel's user or use a server that takes one.`
      );
    case Code.SIGN_IN_METHOD_UNSUPPORTED:
      return (
        <Trans>
          The mail server didn't offer a supported sign-in method. Use a server that offers <code>PLAIN</code> or{" "}
          <code>LOGIN</code>.
        </Trans>
      );
    case Code.INVALID_SENDER:
      return t`The sender address is invalid. Enter a valid email address.`;
    case Code.RECIPIENTS_REFUSED:
      return t`The mail server refused every recipient. Check their addresses.`;
    case Code.SOME_RECIPIENTS_REFUSED:
      return t`The mail server accepted the message for some recipients. Check the refused addresses.`;
    case Code.CONNECTION_MISSING:
      return t`The channel's mail connection is missing. Pick a mail connection for this channel.`;
    case Code.CONNECTION_UNUSABLE:
      return t`Dockwell couldn't use the channel's mail connection. Check its settings.`;
    case Code.INVALID_URL:
      return t`The channel's URL is invalid. Check the URL it sends to.`;
    case Code.UNSUPPORTED_CHANNEL:
      return t`Dockwell couldn't send through this type of channel. Choose a supported channel.`;
    case Code.MESSAGE_UNWRITABLE:
      return t`Dockwell couldn't prepare the message, so it didn't send.`;
    case Code.UNDELIVERED:
      return t`The message didn't go out.`;
    case Code.REPLY_TOO_LARGE:
      return t`The receiver's reply was too large for Dockwell to read.`;
    default:
      return null;
  }
}

/** Translate the subjects Dockwell adds to delivery history. */
export function useDeliverySubject() {
  const { t } = useLingui();
  return (about: string) => {
    if (about === "Test message") return t`Test message`;
    const resolved = "Resolved: ";
    if (about.startsWith(resolved)) {
      const title = about.slice(resolved.length);
      return t`Resolved: ${title}`;
    }
    return about;
  };
}

/** A successful send's subject, or its primary outcome for a list row. */
export function DeliverySummary({ delivery }: { delivery: AlertDelivery }) {
  const subject = useDeliverySubject();
  return deliveryState(delivery) === "delivered" && delivery.about ? (
    subject(delivery.about)
  ) : (
    <DeliveryWords delivery={delivery} compact />
  );
}

const channelFixes = new Set([
  Code.ADDRESS_BLOCKED,
  Code.CONNECTION_MISSING,
  Code.CONNECTION_UNUSABLE,
  Code.INVALID_SENDER,
  Code.INVALID_URL,
  Code.RECEIVER_REFUSED,
  Code.RECIPIENTS_REFUSED,
  Code.SIGN_IN_METHOD_UNSUPPORTED,
  Code.SIGN_IN_REFUSED,
  Code.SIGN_IN_REQUIRES_TLS,
  Code.SIGN_IN_UNAVAILABLE,
  Code.SOME_RECIPIENTS_REFUSED,
  Code.STARTTLS_UNAVAILABLE,
  Code.TIMED_OUT,
  Code.TLS_CERTIFICATE_INVALID,
  Code.UNREACHABLE,
  Code.UNSUPPORTED_CHANNEL,
]);

function DeliveryFix({
  outcome,
  channel,
  inChannelSheet,
}: {
  outcome: AlertDeliveryOutcome;
  channel: string;
  inChannelSheet: boolean;
}) {
  if (!channelFixes.has(outcome.code)) return null;
  const editChannel =
    outcome.code === Code.CONNECTION_MISSING ||
    outcome.code === Code.SIGN_IN_UNAVAILABLE ||
    outcome.reason === Reason.CONNECTION_NOT_MAIL ||
    outcome.reason === Reason.CONNECTION_USED_BY_APP;
  if (outcome.connection && !editChannel) {
    return (
      <span className="alerts-delivery-fix">
        <RouterButtonLink
          to="/connections/$name"
          params={{ name: outcome.connection }}
          size="sm"
          variant="ghost"
          target={inChannelSheet ? "_blank" : undefined}
          rel={inChannelSheet ? "noopener noreferrer" : undefined}
        >
          {inChannelSheet ? <Trans>Open mail connection in a new tab</Trans> : <Trans>Open mail connection</Trans>}
        </RouterButtonLink>
      </span>
    );
  }
  return channel && !inChannelSheet ? (
    <span className="alerts-delivery-fix">
      <RouterButtonLink to="/alerts/channels" search={{ edit: channel }} size="sm" variant="ghost">
        <Trans>Edit channel</Trans>
      </RouterButtonLink>
    </span>
  ) : null;
}

export function DeliveryWords({
  delivery,
  actions = false,
  inChannelSheet = false,
  compact = false,
}: {
  delivery: AlertDelivery;
  actions?: boolean;
  inChannelSheet?: boolean;
  compact?: boolean;
}) {
  const { i18n } = useLingui();
  const outcome = deliveryOutcome(delivery);
  const attempt = outcome.code === Code.GAVE_UP || outcome.code === Code.PENDING ? outcome.lastAttempt : undefined;
  const reply = attempt?.receiverDetail || outcome.receiverDetail;
  const recorded =
    attempt?.recordedDetail || outcome.recordedDetail || (Code[outcome.code] === undefined ? delivery.said : "");
  const before = outcome.code === Code.PENDING ? attempt : undefined;
  const after = outcome.code === Code.GAVE_UP && !compact ? attempt : undefined;
  const space = i18n.locale === "zh-CN" ? "" : " ";
  const primary =
    compact && (outcome.code === Code.RECEIVER_REPLY || Code[outcome.code] === undefined)
      ? { ...outcome, code: delivery.ok ? Code.SENT : Code.UNDELIVERED }
      : outcome;
  return (
    <span className="alerts-delivery-words">
      {before ? (
        <>
          <DeliverySentence outcome={before} />
          {space}
        </>
      ) : null}
      <DeliverySentence outcome={primary} />
      {after ? (
        <>
          {space}
          <DeliverySentence outcome={after} />
        </>
      ) : null}
      {!compact && reply ? (
        <span className="alerts-receiver-reply">
          <Trans>The receiver said</Trans> <q translate="no">{reply}</q>
        </span>
      ) : null}
      {!compact && recorded ? (
        <span className="alerts-receiver-reply">
          <Trans>Recorded as</Trans> <q>{recorded}</q>
        </span>
      ) : null}
      {actions ? (
        <DeliveryFix outcome={attempt ?? outcome} channel={delivery.channel} inChannelSheet={inChannelSheet} />
      ) : null}
    </span>
  );
}
