// SPDX-License-Identifier: AGPL-3.0-only

import type { I18n } from "@lingui/core";
import { msg } from "@lingui/core/macro";

/**
 * Why the fleet guard found no server shown to serve a domain, by its reason code, in the reader's language (ADR
 * 0147), or undefined for a code the panel has no words for: the plan sheet and Traffic path then say the control
 * plane's own sentence. One place for both, so a refusal reads as the plan that caused it did.
 */
export function fleetGapWords(reason: string, i18n: I18n): string | undefined {
  const said = WORDS[reason];
  return said ? i18n._(said) : undefined;
}

const WORDS: Record<string, ReturnType<typeof msg>> = {
  ipv6_unchecked: msg`Dockwell can't check IPv6 from the control server, and no other server could look.`,
  by_hand: msg`Dockwell doesn't read its DNS, so no server can be shown to serve it.`,
  not_seen: msg`No other server's address is in its DNS as Dockwell read it just now.`,
  dns_unclear: msg`Dockwell has no clear reading of its DNS, so no server can be shown in it.`,
  still_in_dns: msg`Remove it from the domain's DNS first, or they get no answer there.`,
  dns_cached: msg`It left DNS only just now, and caches may still hold it.`,
  no_server: msg`No server would be left serving it.`,
  not_shown: msg`No other server has passed two looks in a row in the last 15 s.`,
  no_upstream: msg`No other server reaches a replica this change keeps.`,
  record_not_live: msg`No other server's record is live at its DNS provider.`,
  record_unreadable: msg`Dockwell can't read its records at the DNS provider.`,
  record_unresolved: msg`A write to its records hasn't been answered yet.`,
  no_address: msg`No other server has an address of that family.`,
  entry_unknown: msg`Dockwell can't verify the reserved IP holder at DigitalOcean.`,
  entry_busy: msg`No other proven server has room for the DigitalOcean reserved IP.`,
  no_target: msg`No server left eligible for its Hetzner entry is shown to serve it.`,
  released: msg`Dockwell stops keeping its records, so no server can be shown to serve it.`,
  uncertain: msg`Dockwell can't tell whether its records are live, and no other server is shown to serve it.`,
};

/** Every reason code the panel words, for a test that each reads in every language. */
export const FLEET_GAP_REASONS = Object.keys(WORDS);
