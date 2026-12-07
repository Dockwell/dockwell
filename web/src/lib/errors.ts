// SPDX-License-Identifier: AGPL-3.0-only

import { Code, ConnectError } from "@connectrpc/connect";
import { t } from "@lingui/core/macro";

/** The metadata key the control plane names a failure's reason under (see AuthService). */
const REASON_KEY = "Dockwell-Error";

/** Why a call failed, as the control plane names it, such as "code_rejected"; "" when it doesn't say. */
export function reasonOf(error: unknown): string {
  return ConnectError.from(error).metadata.get(REASON_KEY) ?? "";
}

/** Seconds to wait before trying again, when the control plane says. */
export function retryAfter(error: unknown): number | undefined {
  const value = Number(ConnectError.from(error).metadata.get("Retry-After"));
  return Number.isFinite(value) && value > 0 ? value : undefined;
}

/**
 * The reasons the control plane gives for refusing a call for want of a
 * session: none came with it, or the one that did has ended.
 */
const SIGNED_OUT = new Set(["unauthenticated", "session_ended"]);

/**
 * True when the call failed because there is no session, or it ended. A
 * wrong code or passkey is unauthenticated too, but says so with its own
 * reason, and doesn't count.
 */
export function isSessionEnded(error: unknown): boolean {
  return ConnectError.from(error).code === Code.Unauthenticated && SIGNED_OUT.has(reasonOf(error));
}

/**
 * True when the call was refused because the caller's role doesn't cover it.
 * Trying again won't help: someone has to change the role first.
 */
export function isRoleRefusal(error: unknown): boolean {
  return reasonOf(error) === "needs_role";
}

/** What a browser's fetch says when the request never got an answer, in Chromium, Safari and Firefox. */
const FETCH_FAILED = /^(Failed to fetch|Load failed|NetworkError when attempting to fetch resource)\.?$/i;

/**
 * Whether a call never reached the control plane: the browser's fetch failed (as a
 * TypeError, or Connect's wrapper of one, which keeps its words), or Connect said
 * unavailable with nothing from the server. Any other TypeError is a mistake of the
 * panel's and keeps its words, as does a server's own unavailable, which says what
 * isn't there, such as a server that's offline.
 */
export function isNetworkFailure(error: unknown): boolean {
  if (error instanceof TypeError) return FETCH_FAILED.test(error.message.trim());
  if (!(error instanceof ConnectError)) return false;
  const raw = error.rawMessage.trim();
  if (error.code === Code.Unavailable && raw === "") return true;
  return (error.code === Code.Unknown || error.code === Code.Unavailable) && FETCH_FAILED.test(raw);
}

/** What a role refusal says, wherever it shows: from a call the control plane refused, or one the panel knew not to make. */
export function roleRefusalSentence(): string {
  return t`Your role doesn't let you do this here. Ask an admin to change your role.`;
}

/**
 * The control plane's own message as a sentence, for errors the panel has no
 * words of its own for. API messages start lowercase, as Go errors do. A role
 * refusal can come from any call, so it gets the panel's words here, in the
 * panel's language, wherever it shows.
 */
export function sentence(error: unknown): string {
  if (isRoleRefusal(error)) return roleRefusalSentence();
  if (isNetworkFailure(error)) return t`Can't reach the control plane. Check your connection and try again.`;
  const err = ConnectError.from(error);
  const text = (err.rawMessage || err.message).trim();
  if (!text) return "";
  const ufw = ufwSentence(text);
  if (ufw) return ufw;
  // A domain, an address or a name leads as it's written, and what's in it tells it
  // from a word: bad-db-1, legacy_api, shop2.
  const capital = /^\S*[.:/_\d-]\S*\s/.test(text) ? text : text.charAt(0).toUpperCase() + text.slice(1);
  return /[.!?]$/.test(capital) ? capital : `${capital}.`;
}

// Agent errors can arrive inside a plan, apply or Keep error. Match the
// ufw diagnostics on those paths and keep the rule, address and port as data.
function ufwSentence(text: string): string | undefined {
  const ssh =
    /(?:rule (\S+) currently allows|the original ufw rules do not allow) SSH(?: from (\S+))? on port (\d+)\. Restoring ufw would block new SSH connections/.exec(
      text,
    );
  if (ssh?.[3]) {
    const rule = ssh[1];
    const address = ssh[2];
    const port = ssh[3];
    const fact = rule
      ? address
        ? t`Rule ${rule} currently allows SSH from ${address} on port ${port}.`
        : t`Rule ${rule} currently allows SSH on port ${port}.`
      : address
        ? t`The original ufw rules do not allow SSH from ${address} on port ${port}.`
        : t`The original ufw rules do not allow SSH on port ${port}.`;
    if (text.includes("Move sshd back to a port ufw allows")) {
      return `${fact} ${t`Restoring ufw would block new SSH connections on port ${port}. Move sshd back to a port ufw allows, then try again.`}`;
    }
    if (address) {
      return `${fact} ${t`Restoring ufw would block new SSH connections from ${address}. Sign in over SSH from an address ufw allows and close the session from ${address}, then try again.`}`;
    }
  }
  const unknown = /no known SSH client can reach port (\d+) under the original ufw rules/.exec(text);
  if (unknown?.[1]) {
    const port = unknown[1];
    return t`No known SSH client can reach port ${port} under the original ufw rules, so Dockwell can't verify access after restoring ufw. Sign in over SSH from an address and port ufw allows, then try again.`;
  }
  const control = /rule (\S+) allows control plane traffic on TCP port (\d+) that ufw would block/.exec(text);
  if (control?.[1] && control[2]) {
    const rule = control[1];
    const port = control[2];
    return t`Rule ${rule} allows control plane traffic on TCP port ${port} that ufw would block. Restoring ufw would cut off that access. Move the control plane connection to a route ufw allows, then try again.`;
  }
  const narrowed = /this would narrow (SSH|control plane) access on port (\d+) from imported ufw rule (\S+)\./.exec(
    text,
  );
  if (narrowed?.[2] && narrowed[3]) {
    const port = narrowed[2];
    const rule = narrowed[3];
    return narrowed[1] === "SSH"
      ? t`This would narrow SSH access on port ${port} from imported ufw rule ${rule}. Keep an allow rule that covers the same addresses.`
      : t`This would narrow control plane access on port ${port} from imported ufw rule ${rule}. Keep an allow rule that covers the same addresses.`;
  }
  const denied = /(\S+) would deny TCP port (\d+), which is used to reach the control plane\. Leave that port out/.exec(
    text,
  );
  if (denied?.[1] && denied[2]) {
    const rule = denied[1];
    const port = denied[2];
    return t`${rule} would deny TCP port ${port}, which is used to reach the control plane. Leave that port out.`;
  }
  if (text.includes("live SSH access could not be verified, so Dockwell cannot restore ufw")) {
    return t`Dockwell couldn't verify live SSH access, so it can't restore ufw. Check that sshd is listening and sign in over SSH, then try again.`;
  }
  if (text.includes("ufw's IPv6-off mode would erase the IPv6 chains Docker added")) {
    return t`Docker added IPv6 chains that ufw's IPv6-off mode would erase, so Dockwell can't restore ufw. Set ip6tables to false in /etc/docker/daemon.json, restart Docker, and clear any remaining Docker IPv6 chains before trying again.`;
  }
  if (text.includes("ufw's saved files changed since takeover")) {
    return t`ufw's saved files changed since takeover, so ufw can't be restored as it was. Put back the original ufw configuration and try again.`;
  }
  if (text.includes("ufw's saved files changed during takeover")) {
    return t`ufw's saved files changed during takeover, so Dockwell can't disable ufw. Review its current rules in a new takeover plan.`;
  }
}
