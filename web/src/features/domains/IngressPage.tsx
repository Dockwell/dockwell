// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  Connection,
  DomainService,
  type IngressDomain,
  IngressNeedKind,
  IngressProblem,
  type IngressServer,
  IngressServerSchema,
  IngressState,
  type ListIngressResponse,
  TrafficIngressSchema,
  type TrafficPath,
  TrafficProblem,
} from "@dockwell/api";
import {
  Button,
  Callout,
  CopyButton,
  cx,
  Loading,
  PHONE_QUERY,
  type Status,
  StatusBadge,
  TabNav,
  useMediaQuery,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Navigate } from "@tanstack/react-router";
import { useId, useState } from "react";

import { sentence } from "../../lib/errors";
import { formatMoment } from "../../lib/format";
import { RouterButtonLink, RouterTabLink } from "../../lib/links";
import { useChangeSheet } from "../changes/ChangeSheet";
import { providerDisplayName } from "../dns/dns";
import { UpgradeAgentLink } from "../servers/AgentUpdate";
import { ServerStateFixButton, serverStateKind, useServerState } from "../servers/serverState";
import { useFleetView } from "../servers/useFleet";
import { ActionMenu } from "../shell/ActionMenu";
import { Page } from "../shell/Page";
import { FleetServingError } from "./FleetServing";
import { useRefetchOnFleetChange } from "./fleetLive";
import { useJoin } from "./JoinOffer";
import { percent, Share, useIngressLook } from "./TrafficPath";
import "./IngressPage.css";

/** The fleet's ingress servers over the caller's fleet domains (ADR 0144). */
export function useIngress(enabled: boolean) {
  const read = useQuery(DomainService.method.listIngress, {}, { enabled, refetchInterval: 10_000 });
  // As Domains' fleet view does: read again as soon as a server comes or goes.
  useRefetchOnFleetChange(enabled, () => void read.refetch());
  return read;
}

/**
 * A row as the fleet stands now: a server the live watch says is down reads as
 * down at once, whatever the last read said, as Domains' fleet view overlays it.
 */
export function useLiveRows(rows: readonly IngressServer[] | undefined): IngressServer[] {
  const { servers } = useFleetView();
  return (rows ?? []).map((r) => {
    const live = servers?.find((s) => s.id === r.serverId);
    // A server offered alone isn't ingress, so there's nothing of its serving to say.
    if (!live || serverStateKind(live.connection) === "live" || r.state === IngressState.NOT_INGRESS) return r;
    return create(IngressServerSchema, {
      ...r,
      state: IngressState.NOT_SERVING,
      servingCount: 0,
      problem: live.connection === Connection.PENDING ? TrafficProblem.WAITING_AGENT : TrafficProblem.OFFLINE,
      message: "",
      domains: r.domains.map((d) => ({ ...d, serving: false })),
    });
  });
}

/**
 * Domains' two tabs in fleet mode, two servers or more: Domains and Ingress. With one
 * server there are none.
 */
export function DomainsTabs({ domains, ingress }: { domains?: number | undefined; ingress?: number | undefined }) {
  const { t } = useLingui();
  const { fleet } = useFleetView();
  if (!fleet) return null;
  return (
    // Named without "Domains", whose "main" a lookup of the rail ("Main") would match.
    <TabNav label={t`Sites and ingress`} className="domains-tabs">
      <RouterTabLink to="/domains" activeOptions={{ exact: true, includeSearch: false }} count={domains}>
        <Trans>Domains</Trans>
      </RouterTabLink>
      <RouterTabLink to="/domains/ingress" count={ingress}>
        <Trans>Ingress</Trans>
      </RouterTabLink>
    </TabNav>
  );
}

/**
 * The Ingress tab's count on Domains, from the traffic paths Domains already reads:
 * every server that's ingress for a fleet domain, or awaited by one. It asks no agent
 * anything of its own.
 */
export function ingressCount(paths: ReadonlyMap<string, TrafficPath>): number | undefined {
  const ids = new Set<string>();
  for (const p of paths.values()) {
    if (p.oneServer) continue;
    for (const i of p.ingress) ids.add(i.serverId);
    for (const a of p.awaiting) ids.add(a.serverId);
  }
  return ids.size > 0 ? ids.size : undefined;
}

/** The header line: how many serve, and who keeps the records. */
function useSummary(res: ListIngressResponse | undefined, rows: readonly IngressServer[]): string | undefined {
  const { t } = useLingui();
  const s = res?.summary;
  // A server offered alone isn't one of the ingress servers (ADR 0145).
  const ingress = rows.filter((r) => r.state !== IngressState.NOT_INGRESS);
  if (!s || ingress.length === 0) return undefined;
  // Counted from the rows as they stand now, so a server the watch says went down
  // isn't still counted as serving.
  const serving = ingress.filter(
    (r) => r.state === IngressState.SERVING || r.state === IngressState.SERVING_SOME,
  ).length;
  const total = ingress.length;
  const parts = [t`${serving} of ${total} serving`];
  const names = s.dnsProviders.map((k) => providerDisplayName(k));
  if (names.length === 1) {
    const provider = names[0];
    parts.push(t`DNS at ${provider}`);
  } else if (names.length > 1) {
    const count = names.length;
    parts.push(t`DNS at ${count} providers`);
  } else if (s.ownerDns) {
    parts.push(t`DNS you keep`);
  }
  return parts.join(" · ");
}

/** The Ingress tab on Domains. */
export function IngressPage() {
  const { t } = useLingui();
  const { fleet, servers } = useFleetView();
  const read = useIngress(fleet);
  const list = useLiveRows(read.data?.servers);
  const lead = useSummary(read.data, list);
  const join = useJoin();
  // Servers offered for fleet domains they aren't on (ADR 0145).
  const offered = list.filter((s) => s.offered > 0);
  const ingress = read.data?.servers.filter((s) => s.state !== IngressState.NOT_INGRESS).length;
  // With one server there's no Ingress tab: Domains is where it's all said.
  if (servers !== undefined && !fleet) return <Navigate to="/domains" replace />;
  const add =
    offered.length > 0 ? (
      <ActionMenu
        label={t`Add ingress server`}
        actions={offered.map((s) => {
          const count = s.offered;
          return {
            id: s.serverId,
            label: s.name,
            badge: t`can serve ${count}`,
            onSelect: () => join({ serverId: s.serverId, name: s.name }),
          };
        })}
        trigger={(props) => (
          <Button size="sm" icon="plus" {...props}>
            <Trans>Add ingress server</Trans>
          </Button>
        )}
      />
    ) : undefined;
  return (
    <Page
      title={t`Domains`}
      back="/more"
      lead={lead}
      phoneSub={lead}
      actions={add}
      className="domains-page ingress-page"
    >
      <DomainsTabs ingress={ingress} />
      {read.error && read.data ? (
        // The last read stands, said to be out of date, as Domains' fleet view says it.
        <FleetServingError stale isFetching={read.isFetching} onRetry={() => void read.refetch()} />
      ) : null}
      {read.error && !read.data ? (
        <Callout
          tone="critical"
          title={t`Can't read the ingress servers`}
          actions={
            <Button onClick={() => void read.refetch()} loading={read.isFetching}>
              <Trans>Try again</Trans>
            </Button>
          }
        >
          {sentence(read.error)}
        </Callout>
      ) : !read.data ? (
        <Loading label={t`Reading the ingress servers`} />
      ) : list.length === 0 ? (
        <p className="ingress-none">
          <Trans>No domain of yours is served from every server yet.</Trans>
        </p>
      ) : (
        <ul className="ingress-list" aria-label={t`Ingress servers`}>
          <li className="ingress-head" aria-hidden="true">
            <span>
              <Trans>Server</Trans>
            </span>
            <span>
              <Trans>State</Trans>
            </span>
            <span>
              <Trans>Share of connections, last 5 min</Trans>
            </span>
            <span>
              <Trans>Domains</Trans>
            </span>
            <span />
          </li>
          {list.map((s) => (
            <IngressRow key={s.serverId} server={s} />
          ))}
        </ul>
      )}
    </Page>
  );
}

/** How a server stands, as a badge and the reason under it. */
function useStateLook(): (s: IngressServer) => { status: Status; word: string; reason: string } {
  const { t, i18n } = useLingui();
  const look = useIngressLook();
  const at = (ts: IngressServer["readAt"]) => (ts ? formatMoment(timestampDate(ts), i18n.locale) : "");
  return (s) => {
    switch (s.state) {
      case IngressState.SERVING:
        return { status: "healthy", word: t`Serving`, reason: "" };
      case IngressState.SERVING_SOME: {
        const serving = s.servingCount;
        const of = s.domains.filter((d) => !d.awaited).length;
        return { status: "degraded", word: t`Serving ${serving} of ${of}`, reason: "" };
      }
      case IngressState.LEAVING: {
        const stops = at(s.stopsAt);
        return { status: "deploying", word: t`Leaving`, reason: stops ? t`Stops at ${stops}` : "" };
      }
      case IngressState.NOT_INGRESS:
        return { status: "stopped", word: t`Not ingress`, reason: "" };
      case IngressState.UNKNOWN: {
        const said = at(s.readAt);
        return {
          status: "unknown",
          word: t`Can't tell`,
          reason: said ? t`As it said at ${said}, over 30 s ago` : t`It hasn't said yet`,
        };
      }
      default: {
        // Traffic path's words for why, and the agent's own only where they're given.
        const l = look(
          create(TrafficIngressSchema, {
            serverId: s.serverId,
            serverName: s.name,
            healthy: false,
            problem: s.problem,
            message: s.message,
          }),
        );
        const byCode =
          s.problem === TrafficProblem.INGRESS
            ? s.ingressProblem === IngressProblem.PORTS_TAKEN
              ? t`Something else holds its ports 80 or 443`
              : s.ingressProblem === IngressProblem.SUBNET_TAKEN
                ? t`Another network holds its ingress network's addresses`
                : s.ingressProblem === IngressProblem.NOT_RUNNING
                  ? t`Its proxy isn't running`
                  : ""
            : "";
        return { status: l.status === "healthy" ? "down" : l.status, word: t`Not serving`, reason: l.reason || byCode };
      }
    }
  };
}

function IngressRow({ server: s }: { server: IngressServer }) {
  const { t } = useLingui();
  const look = useStateLook()(s);
  const [open, setOpen] = useState(false);
  const listId = useId();
  const count = s.domains.length;
  const shared = percent(s.share);
  const offered = s.offered;
  const notIngress = s.state === IngressState.NOT_INGRESS;
  return (
    <li className={cx("ingress-row", s.state === IngressState.NOT_SERVING && "is-down", notIngress && "is-offered")}>
      <div className="ingress-server">
        <span className="ingress-name">{s.name}</span>
        <span className="ingress-meta">{[s.region, ...s.addresses].filter(Boolean).join(" · ")}</span>
      </div>
      <div className="ingress-state">
        <StatusBadge status={look.status} label={look.word} labelIsState />
        {look.reason ? <span className="ingress-reason">{look.reason}</span> : null}
      </div>
      <div className="ingress-share">
        {notIngress ? null : (
          <>
            <Share share={s.share} />
            <span className="ingress-meta">{t`${shared} of connections`}</span>
          </>
        )}
      </div>
      <div className="ingress-domains">
        {notIngress ? (
          <span className="ingress-meta">{t`Can serve ${offered}`}</span>
        ) : (
          <Button
            size="sm"
            variant="ghost"
            aria-expanded={open}
            aria-controls={listId}
            onClick={() => setOpen((o) => !o)}
          >
            {plural(count, { one: "# domain", other: "# domains" })}
          </Button>
        )}
      </div>
      <div className="ingress-need">
        <NeedAction server={s} />
        <MoreDomains server={s} />
      </div>
      {open ? (
        <ul id={listId} className="ingress-domain-list">
          {s.domains.map((d) => (
            <DomainLine key={d.domain} domain={d} />
          ))}
        </ul>
      ) : null}
    </li>
  );
}

function DomainLine({ domain: d }: { domain: IngressDomain }) {
  const { t } = useLingui();
  const word = d.awaited
    ? t`Added once it can serve`
    : d.leaving
      ? t`Leaving`
      : d.serving
        ? t`Serving`
        : d.unchecked
          ? t`Not looked at yet`
          : t`Not serving`;
  return (
    <li>
      <StatusBadge
        status={d.serving ? "healthy" : d.awaited || d.leaving ? "deploying" : d.unchecked ? "unknown" : "down"}
        label={d.domain}
        meta={word}
      />
    </li>
  );
}

/**
 * A server offered for more domains whose row needs something else first: on a
 * phone, which has no header to pick it from, its row picks it, beside the need
 * (ADR 0145, the review's M6). A wider screen has Add ingress server.
 */
function MoreDomains({ server: s }: { server: IngressServer }) {
  const { t } = useLingui();
  const phone = useMediaQuery(PHONE_QUERY);
  const join = useJoin();
  if (!phone || s.offered === 0 || s.need?.kind === IngressNeedKind.ADD) return null;
  const name = s.name;
  return (
    <ActionMenu
      label={t`More for ${name}`}
      actions={[
        {
          id: "add",
          label: plural(s.offered, { one: "Add to # domain", other: "Add to # domains" }),
          onSelect: () => join({ serverId: s.serverId, name: s.name }),
        },
      ]}
      trigger={(props) => <Button size="sm" variant="ghost" icon="more" {...props} />}
    />
  );
}

/** The one action a server needs, where the caller may take it; the control plane says which. */
function NeedAction({ server: s }: { server: IngressServer }) {
  const { t } = useLingui();
  const { servers } = useFleetView();
  const stateOf = useServerState();
  const sheet = useChangeSheet();
  const join = useJoin();
  const client = createClient(DomainService, useTransport());
  const need = s.need;
  if (!need) return null;
  const server = s.name;
  switch (need.kind) {
    case IngressNeedKind.BRING_BACK: {
      const known = servers?.find((x) => x.id === s.serverId);
      return known ? <ServerStateFixButton state={stateOf(known)} size="sm" /> : null;
    }
    case IngressNeedKind.UPDATE_AGENT:
      return <UpgradeAgentLink serverIds={[s.serverId]} />;
    case IngressNeedKind.SEND_CERTIFICATE: {
      const domain = need.domain;
      return (
        <Button
          size="sm"
          onClick={() =>
            sheet.open({
              kind: "plan",
              make: () => client.planFleetDomain({ domain, fleet: true, sendCertificate: s.serverId }),
            })
          }
        >
          <Trans>Send {server} the certificate</Trans>
        </Button>
      );
    }
    case IngressNeedKind.PRIVATE_NETWORK:
      return (
        <RouterButtonLink to="/servers/$serverId" params={{ serverId: s.serverId }} size="sm">
          <Trans>Turn on the private network</Trans>
        </RouterButtonLink>
      );
    case IngressNeedKind.ADD:
      return (
        <Button size="sm" onClick={() => join({ serverId: s.serverId, name: s.name })}>
          {plural(s.offered, { one: "Add to # domain", other: "Add to # domains" })}
        </Button>
      );
    case IngressNeedKind.COPY_RECORDS:
      return <CopyButton text={need.records.join("\n")} label={t`Copy records`} copiedLabel={t`Records copied`} />;
    default:
      return null;
  }
}
