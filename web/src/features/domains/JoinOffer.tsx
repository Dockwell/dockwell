// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { DomainService, IngressState } from "@dockwell/api";
import { Button } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { useLingui } from "@lingui/react/macro";

import { useInstallAdmin } from "../apps/publish";
import { useMay } from "../auth/may";
import { type Opening, useChangeSheet } from "../changes/ChangeSheet";
import "./JoinOffer.css";

/** A server a join adds to fleet domains, by ID and name. */
export interface Joining {
  serverId: string;
  name: string;
}

/**
 * Opens the plan that adds a server that joined to the fleet domains it's offered
 * for, or to those named (ADR 0145). Each domain gets a line: added, added and
 * sending its certificate key, or left out with why. A developer whose plan
 * sends a key, which only an install admin may apply, can plan the rest alone.
 */
export function useJoin(): (server: Joining, domains?: readonly string[], onClose?: () => void) => void {
  const { t } = useLingui();
  const client = createClient(DomainService, useTransport());
  const sheet = useChangeSheet();
  const may = useMay();
  // Only an install admin applies a first key (roles.go's installWide).
  const admin = useInstallAdmin();
  // Joins are a developer's for their projects' domains: the offer says which.
  const allowed = may(DomainService.method.planIngressJoin).allowed;
  const opening = (server: Joining, domains: readonly string[], onClose?: () => void): Opening => ({
    kind: "plan",
    planningLabel: t`Planning`,
    ...(onClose ? { onClose } : {}),
    make: async () => {
      const res = await client.planIngressJoin({ serverId: server.serverId, domains: [...domains] });
      const name = server.name;
      const notes = res.domains.map((d) => {
        const domain = d.domain;
        // A domain left out is named in its own words.
        if (!d.added) return d.message;
        return d.sendsKey ? t`${domain} · Added, with its certificate key` : t`${domain} · Added`;
      });
      const keyed = res.domains.filter((d) => d.added && d.sendsKey).map((d) => d.domain);
      const others = res.domains.filter((d) => d.added && !d.sendsKey).map((d) => d.domain);
      const narrowed = domains.length > 0;
      // Only an install admin applies a first key; a developer can plan the rest alone.
      const choice =
        !admin && keyed.length > 0 && others.length > 0
          ? {
              label: plural(others.length, { one: "Add to the # other only", other: "Add to the # others only" }),
              on: false,
              description: t`An install admin applies this, as it sends ${name} certificate keys.`,
              flip: () => opening(server, others, onClose),
            }
          : !admin && narrowed && keyed.length === 0 && others.length > 0
            ? {
                label: plural(others.length, { one: "Add to the # other only", other: "Add to the # others only" }),
                on: true,
                description: t`Leaves out the domains whose keys an install admin sends.`,
                flip: () => opening(server, [], onClose),
              }
            : undefined;
      if (!admin && keyed.length > 0 && others.length === 0) {
        notes.push(t`An install admin applies this, as it sends ${name} certificate keys.`);
      }
      return {
        change: res.change,
        ...(res.change ? {} : { nothing: t`No fleet domain can take ${name} now.` }),
        notes,
        choice,
      };
    },
  });
  return (server, domains = [], onClose) => {
    if (allowed) sheet.open(opening(server, domains, onClose));
  };
}

/**
 * A server that just joined, offered for the fleet domains the caller may plan:
 * how many, and the button that adds it to them. Nothing when there are none.
 */
export function JoinOffer({ server, onOpen }: { server: Joining; onOpen?: () => void }) {
  const { t } = useLingui();
  const join = useJoin();
  const read = useQuery(DomainService.method.listIngress, {}, { enabled: server.serverId !== "" });
  // A server that just joined is ingress for none of them yet.
  const row = read.data?.servers.find((s) => s.serverId === server.serverId && s.state === IngressState.NOT_INGRESS);
  const offered = row?.offered ?? 0;
  if (offered === 0) return null;
  const domains = plural(offered, { one: "# domain", other: "# domains" });
  const name = server.name;
  return (
    <div className="join-offer" aria-live="polite">
      <span>{t`${name} can serve ${domains}`}</span>
      <Button
        size="sm"
        variant="primary"
        onClick={() => {
          onOpen?.();
          join(server);
        }}
      >
        {plural(offered, { one: "Add to # domain", other: "Add to # domains" })}
      </Button>
    </div>
  );
}
