// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { ConnectError } from "@connectrpc/connect";
import {
  type AlertDelivery,
  type AlertDeliveryOutcome,
  AlertDeliveryOutcomeSchema,
  AlertDeliverySchema,
  AlertDeliveryOutcome_Code as Code,
  AlertDeliveryOutcome_Reason as Reason,
} from "@dockwell/api";

const knownLegacy = new Map<string, Code>([
  ["it resolved before this went", Code.RESOLVED_BEFORE_SEND],
  ["the channel was removed", Code.CHANNEL_REMOVED],
  ["connection refused", Code.UNREACHABLE],
  ["no such host", Code.UNREACHABLE],
  ["it couldn't be reached", Code.UNREACHABLE],
  ["connection reset by peer", Code.UNREACHABLE],
  ["connection aborted", Code.UNREACHABLE],
  ["software caused connection abort", Code.UNREACHABLE],
  ["network is unreachable", Code.UNREACHABLE],
  ["network is down", Code.UNREACHABLE],
  ["network dropped connection on reset", Code.UNREACHABLE],
  ["connection reset by remote host", Code.UNREACHABLE],
  ["operation was canceled", Code.UNREACHABLE],
  ["no route to host", Code.UNREACHABLE],
  ["host is down", Code.UNREACHABLE],
  ["broken pipe", Code.UNREACHABLE],
  ["EOF", Code.UNREACHABLE],
  ["unexpected EOF", Code.UNREACHABLE],
  ["use of closed network connection", Code.UNREACHABLE],
  ["context canceled", Code.UNREACHABLE],
  ["i/o timeout", Code.TIMED_OUT],
  ["operation timed out", Code.TIMED_OUT],
  ["context deadline exceeded", Code.TIMED_OUT],
  ["the address is one Dockwell sends nothing to", Code.ADDRESS_BLOCKED],
  ["the answer is longer than Dockwell reads", Code.REPLY_TOO_LARGE],
  ["its URL isn't one to send to", Code.INVALID_URL],
  ["this channel sends nowhere Dockwell knows of", Code.UNSUPPORTED_CHANNEL],
  ["Dockwell couldn't write the message", Code.MESSAGE_UNWRITABLE],
  ["Dockwell sends a password only over TLS, so it sent nothing", Code.SIGN_IN_REQUIRES_TLS],
  ["who it comes from isn't an email address", Code.INVALID_SENDER],
  ["no answer in time", Code.TIMED_OUT],
]);

const legacyMailReasons = new Map([
  ["isn't a mail server", Reason.CONNECTION_NOT_MAIL],
  ["can't send alert email", Reason.MAIL_TRANSPORT],
  ["is marked shared", Reason.CONNECTION_SHARED],
  ["is used by an app link", Reason.CONNECTION_USED_BY_APP],
]);

const legacyAddressReasons = new Map([
  ["where a cloud keeps its metadata service", Reason.ADDRESS_METADATA],
  ["a link-local address, where a cloud keeps its metadata service", Reason.ADDRESS_METADATA],
  ["a link-local address", Reason.ADDRESS_LINK_LOCAL],
  ["a multicast address", Reason.ADDRESS_MULTICAST],
  ["an unspecified address", Reason.ADDRESS_UNSPECIFIED],
  ["a broadcast address", Reason.ADDRESS_BROADCAST],
  ["a reserved address", Reason.ADDRESS_RESERVED],
  ["this server's own address", Reason.ADDRESS_THIS_SERVER],
  ["one of this server's own addresses", Reason.ADDRESS_THIS_SERVER],
  ["an address on a private network", Reason.ADDRESS_PRIVATE],
  ["on the internet, where nothing goes without TLS", Reason.ADDRESS_REQUIRES_TLS],
  [
    "an address on the fleet's private network, which only the ingress proxy and its probes reach",
    Reason.ADDRESS_FLEET_NETWORK,
  ],
]);

function legacyReason(reasons: ReadonlyMap<string, Reason>, words: string): Reason | undefined {
  const clipped = words.endsWith("…");
  const prefix = clipped ? words.slice(0, -1) : words;
  if (clipped && prefix.length < 3) return undefined;
  const exact = reasons.get(prefix);
  if (exact) return exact;
  const matches = new Set(
    [...reasons]
      .filter(([known]) => prefix.startsWith(known) || (clipped && known.startsWith(prefix)))
      .map(([, reason]) => reason),
  );
  return matches.size === 1 ? matches.values().next().value : undefined;
}

/** An address restriction must match exactly, or have one meaning when clipped. */
function legacyAddressReason(words: string): Reason | undefined {
  if (!words.endsWith("…")) return legacyAddressReasons.get(words);
  const prefix = words.slice(0, -1);
  if (prefix.length < 8) return undefined;
  const exact = legacyAddressReasons.get(prefix);
  if (exact) return exact;
  const matches = new Set(
    [...legacyAddressReasons].filter(([known]) => known.startsWith(prefix)).map(([, reason]) => reason),
  );
  return matches.size === 1 ? matches.values().next().value : undefined;
}

function completeName(name: string | undefined): string | undefined {
  return name?.endsWith("…") ? undefined : name;
}

function startsWithLegacy(line: string, prefix: string): boolean {
  const clipped = line.endsWith("…") ? line.slice(0, -1).trimEnd() : "";
  return line.startsWith(prefix) || (clipped.length >= 3 && prefix.startsWith(clipped));
}

/** A connection can refuse a test before any message is sent. */
export function deliveryFromError(error: unknown, channel: string): AlertDelivery | undefined {
  const outcome = ConnectError.from(error).findDetails(AlertDeliveryOutcomeSchema)[0];
  return outcome ? create(AlertDeliverySchema, { channel, outcome }) : undefined;
}

function legacyAttempt(said: string, ok: boolean): AlertDeliveryOutcome | undefined {
  if (!said) return undefined;
  const code = knownLegacy.get(said);
  if (code) return create(AlertDeliveryOutcomeSchema, { code });
  if (
    /^(?:no such host:|dial tcp|read tcp|write tcp|lookup |tls:|remote error: tls:|connect: |read: |write: |recvfrom: |sendto: )/.test(
      said,
    )
  ) {
    return create(AlertDeliveryOutcomeSchema, { code: Code.UNREACHABLE });
  }
  const signIn = /^the mail server refused sign-in(?: for connection ([^ ]+))? \((\d{3})\)/.exec(said);
  if (signIn) {
    return create(AlertDeliveryOutcomeSchema, {
      code: Code.SIGN_IN_REFUSED,
      connection: signIn[1],
      status: Number(signIn[2]),
    });
  }
  if (said.startsWith("the mail server refused sign-in") && said.endsWith("…")) {
    return create(AlertDeliveryOutcomeSchema, { code: Code.SIGN_IN_REFUSED });
  }
  if (said.startsWith("the server doesn't offer STARTTLS")) {
    return create(AlertDeliveryOutcomeSchema, { code: Code.STARTTLS_UNAVAILABLE });
  }
  if (said.startsWith("the server doesn't offer to sign in")) {
    const connection = /Pick a mail connection other than (\S+) /.exec(said)?.[1];
    return create(AlertDeliveryOutcomeSchema, { code: Code.SIGN_IN_UNAVAILABLE, connection });
  }
  const unsupported = "doesn't offer PLAIN or LOGIN sign-in";
  if (said.startsWith(`the server ${unsupported}`) || said.startsWith("the server signs in with ")) {
    return create(AlertDeliveryOutcomeSchema, { code: Code.SIGN_IN_METHOD_UNSUPPORTED });
  }
  const mailServer = /^the mail server for connection (\S+)(?: (.*))?$/.exec(said);
  if (mailServer && (!completeName(mailServer[1]) || startsWithLegacy(mailServer[2] ?? "", unsupported))) {
    return create(AlertDeliveryOutcomeSchema, {
      code: Code.SIGN_IN_METHOD_UNSUPPORTED,
      connection: completeName(mailServer[1]),
    });
  }
  if (said.startsWith("its certificate isn't valid:")) {
    return create(AlertDeliveryOutcomeSchema, { code: Code.TLS_CERTIFICATE_INVALID });
  }
  const blocked = /^(?:[^ ]+) is (.+)$/.exec(said)?.[1];
  if (blocked) {
    const delimiter = blocked.indexOf(", so Dockwell sends nothing there");
    const why = delimiter < 0 ? (blocked.split(", so ")[0] ?? "") : blocked.slice(0, delimiter);
    const reason = legacyAddressReason(why);
    if (delimiter >= 0 || (said.endsWith("…") && reason)) {
      return create(AlertDeliveryOutcomeSchema, { code: Code.ADDRESS_BLOCKED, reason });
    }
  }
  if (said.includes("isn't an address to connect to: the address is one Dockwell sends nothing to")) {
    return create(AlertDeliveryOutcomeSchema, { code: Code.ADDRESS_BLOCKED });
  }
  const missing = /^alert channel can't send through connection ([^,]*)(?:,|$)/.exec(said);
  if (missing) {
    return create(AlertDeliveryOutcomeSchema, { code: Code.CONNECTION_MISSING, connection: completeName(missing[1]) });
  }
  const problem = /^connection (\S+)(?: (.*))?$/.exec(said);
  if (problem) {
    const suffix = problem[2] ?? "";
    let reason = legacyReason(legacyMailReasons, suffix);
    if (reason === Reason.MAIL_TRANSPORT) {
      const blocked = suffix.split(", as that's ")[1];
      if (blocked) reason = legacyAddressReason(blocked) ?? reason;
    }
    if (reason || said.endsWith("…")) {
      return create(AlertDeliveryOutcomeSchema, {
        code: Code.CONNECTION_UNUSABLE,
        connection: completeName(problem[1]),
        reason,
      });
    }
  }
  const password = /^an app holds the password of connection ([^.]*)(?:\.|$)/.exec(said);
  if (password) {
    return create(AlertDeliveryOutcomeSchema, {
      code: Code.CONNECTION_UNUSABLE,
      connection: completeName(password[1]),
      reason: Reason.APP_HOLDS_PASSWORD,
    });
  }
  const unreadable = /^Dockwell couldn't read mail connection(?: (.*))?$/.exec(said);
  if (unreadable) {
    return create(AlertDeliveryOutcomeSchema, {
      code: Code.CONNECTION_UNUSABLE,
      connection: completeName(unreadable[1]),
      reason: unreadable[1] ? Reason.CONNECTION_UNREADABLE : Reason.CHANNEL_UNREADABLE,
    });
  }
  const recipients = "the server refused every address: ";
  if (said.startsWith(recipients)) {
    return create(AlertDeliveryOutcomeSchema, {
      code: Code.RECIPIENTS_REFUSED,
      receiverDetail: said.slice(recipients.length),
    });
  }
  if (ok && said.startsWith("accepted by ")) {
    const detail = /; it refused (.*)$/.exec(said)?.[1];
    return create(AlertDeliveryOutcomeSchema, {
      code: detail ? Code.SOME_RECIPIENTS_REFUSED : Code.SENT,
      receiverDetail: detail,
    });
  }
  const status = /^([1-9]\d{2})(?: (.*))?$/.exec(said);
  if (status) {
    const number = Number(status[1]);
    return create(AlertDeliveryOutcomeSchema, {
      code: ok ? Code.SENT : number === 429 ? Code.RATE_LIMITED : Code.RECEIVER_REFUSED,
      status: number,
      receiverDetail: status[2],
    });
  }
  return create(AlertDeliveryOutcomeSchema, { code: ok ? Code.SENT : Code.UNDELIVERED, recordedDetail: said });
}

/** Older control planes return only the line. Current ones also decode stored legacy rows. */
export function deliveryOutcome(delivery: AlertDelivery): AlertDeliveryOutcome {
  const { outcome, said, ok } = delivery;
  if (outcome?.code) return outcome;
  if (said.startsWith("Dockwell gave up after ")) {
    const detail = said.indexOf(": ");
    const lastAttempt = detail < 0 ? undefined : legacyAttempt(said.slice(detail + 2), false);
    return create(AlertDeliveryOutcomeSchema, { code: Code.GAVE_UP, lastAttempt });
  }
  return (
    legacyAttempt(said, ok) ??
    create(AlertDeliveryOutcomeSchema, {
      code: ok ? Code.SENT : delivery.alertId ? Code.PENDING : Code.UNDELIVERED,
    })
  );
}
