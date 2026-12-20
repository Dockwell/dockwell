// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DomainService,
  IngressProblem,
  type RequestTrace,
  TraceCertificateHolder,
  TraceDnsMode,
  type TraceHop,
  type TraceIngress,
  TraceProblem,
  type TraceReplica,
  type TraceRoute,
  TraceState,
  type TraceStep,
  TraceStepKind,
  TraceUnknownKind,
  TrafficBalancing,
  TrafficIngressSchema,
} from "@dockwell/api";
import {
  Button,
  CopyButton,
  cx,
  Icon,
  type IconName,
  SelectField,
  Sheet,
  type Status,
  StatusBadge,
  TextField,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { type FormEvent, type ReactNode, type RefObject, useId, useRef, useState } from "react";

import { sentence } from "../../lib/errors";
import { formatMoment } from "../../lib/format";
import { AddDomainSheet } from "../apps/AddDomainSheet";
import { usePlaces, useServices } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink, useMayUpgradeAgents } from "../servers/AgentUpdate";
import { ServerStateFixButton } from "../servers/serverState";
import { useIngressLook } from "./TrafficPath";
import "./TraceRequest.css";

/** A state as a badge's status. */
function statusOf(state: TraceState): Status {
  switch (state) {
    case TraceState.OK:
      return "healthy";
    case TraceState.NOTE:
      return "running";
    case TraceState.PROBLEM:
      return "down";
    case TraceState.PENDING:
      return "deploying";
    default:
      return "unknown";
  }
}

/** The URL to start from: the domain's own, as a person would type it. */
function startOf(domain: string | undefined): string {
  return domain ? `https://${domain}/` : "";
}

/**
 * Trace a request, computed (ADR 0144): where a request for a URL would go, from
 * what Dockwell knows, with the first step that fails and how to put it right. It
 * sends nothing to the app.
 */
export function TraceRequest({
  domain,
  onOpenTraffic,
  inputRef,
  bare = false,
}: {
  /** The domain to start from; the URL can name any of the caller's domains. */
  domain?: string | undefined;
  /** Opens a domain's Traffic path, where a fix lives; absent inside it. */
  onOpenTraffic?: ((domain: string) => void) | undefined;
  /** The URL field, for a sheet that opens on it. */
  inputRef?: RefObject<HTMLInputElement | null> | undefined;
  /** Inside a sheet of its own: no frame, and the sheet's title says what it is. */
  bare?: boolean | undefined;
}) {
  const { t } = useLingui();
  const headingId = useId();
  const [typed, setTyped] = useState(startOf(domain));
  const [asked, setAsked] = useState<{ url: string; n: number } | undefined>();
  const read = useQuery(
    DomainService.method.traceRequest,
    { url: asked?.url ?? "" },
    // Each Trace asks again: a trace is a reading, not something to keep.
    { enabled: asked !== undefined, retry: false, staleTime: 0, gcTime: 0 },
  );
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!typed.trim()) return;
    setAsked((was) => ({ url: typed.trim(), n: (was?.n ?? 0) + 1 }));
    if (asked?.url === typed.trim()) void read.refetch();
  };
  const trace = read.data?.trace;
  return (
    <section className={cx("trace", bare && "is-bare")} aria-labelledby={headingId}>
      {/* A sheet of its own says it in its title; its heading stays for screen readers. */}
      <h3 id={headingId} className={bare ? "dw-sr" : "trace-title"}>
        <Trans>Trace a request</Trans>
      </h3>
      <form className="trace-form" onSubmit={submit}>
        <TextField
          className="trace-url"
          aria-label={t`URL to trace`}
          mono
          size="sm"
          prefix="GET"
          value={typed}
          placeholder="https://example.com/cart"
          onChange={(e) => setTyped(e.target.value)}
          ref={inputRef}
          inputMode="url"
          spellCheck={false}
          autoCapitalize="off"
        />
        <Button type="submit" size="sm" icon={trace ? "refresh" : undefined} loading={read.isFetching}>
          {trace ? <Trans>Trace again</Trans> : <Trans>Trace</Trans>}
        </Button>
      </form>
      {read.error ? (
        <p className="trace-error" role="alert">
          {sentence(read.error)}
        </p>
      ) : trace ? (
        <TraceResult trace={trace} onOpenTraffic={onOpenTraffic} />
      ) : null}
    </section>
  );
}

/** A Domains page sheet that traces any of the caller's domains. */
export function TraceSheet({
  domain,
  onClose,
  onOpenTraffic,
}: {
  domain?: string | undefined;
  onClose: () => void;
  onOpenTraffic?: ((domain: string) => void) | undefined;
}) {
  const { t } = useLingui();
  // A sheet opened to trace takes the URL first.
  const field = useRef<HTMLInputElement>(null);
  return (
    <Sheet
      open
      onClose={onClose}
      title={t`Trace a request`}
      subtitle={domain}
      width={720}
      className="trace-sheet"
      initialFocusRef={field}
    >
      <TraceRequest domain={domain} onOpenTraffic={onOpenTraffic} inputRef={field} bare />
    </Sheet>
  );
}

function TraceResult({
  trace,
  onOpenTraffic,
}: {
  trace: RequestTrace;
  onOpenTraffic?: ((domain: string) => void) | undefined;
}) {
  const { t, i18n } = useLingui();
  const [through, setThrough] = useState<string | undefined>();
  const ingress = trace.ingress.find((i) => i.serverId === through) ?? trace.ingress[0];
  const dns = trace.steps.find((s) => s.kind === TraceStepKind.DNS);
  const route = trace.steps.find((s) => s.kind === TraceStepKind.ROUTE);
  const at = (ts: { seconds: bigint; nanos: number } | undefined) =>
    ts ? formatMoment(timestampDate(ts as Parameters<typeof timestampDate>[0]), i18n.locale) : "";
  const throughLabel = (i: TraceIngress) => {
    const name = i.serverName;
    const how = outcome(i);
    return t`Through ${name} · ${how}`;
  };
  const outcome = (i: TraceIngress) =>
    i.state === TraceState.PROBLEM
      ? t`fails`
      : i.state === TraceState.OK || i.state === TraceState.NOTE
        ? t`passes`
        : t`can't tell`;
  return (
    <div className="trace-out">
      <ResultLine trace={trace} onOpenTraffic={onOpenTraffic} />
      {trace.ingress.length > 1 ? (
        <SelectField
          className="trace-through"
          size="sm"
          aria-label={t`Ingress server`}
          value={ingress?.serverId ?? ""}
          onChange={(e) => setThrough(e.target.value)}
          options={trace.ingress.map((i) => ({ value: i.serverId, label: throughLabel(i) }))}
        />
      ) : null}
      <ol className="trace-steps">
        {dns ? (
          <StepItem icon="globe" step={dns} title={t`DNS`}>
            <DnsMeta trace={trace} step={dns} at={at} />
          </StepItem>
        ) : null}
        {ingress ? <IngressItems ingress={ingress} /> : null}
        {route ? (
          <StepItem icon="link" step={route} title={`${trace.domain}${route.route?.path || "/"}`} mono>
            <RouteMeta route={route.route} step={route} plain={trace.plainHttp} />
            {trace.hops.map((hop) => (
              <HopLine key={hop.url} hop={hop} />
            ))}
          </StepItem>
        ) : null}
        {ingress ? <ReplicaItem ingress={ingress} /> : null}
      </ol>
      <Unknowns trace={trace} />
    </div>
  );
}

/** The trace's one line: the first step that fails, with its fix. */
function ResultLine({
  trace,
  onOpenTraffic,
}: {
  trace: RequestTrace;
  onOpenTraffic?: ((domain: string) => void) | undefined;
}) {
  const { t } = useLingui();
  const r = trace.result;
  const may = useMay();
  const sheet = useChangeSheet();
  const client = createClient(DomainService, useTransport());
  const server = r?.serverName ?? "";
  const domain = trace.domain;
  const services = useServices().data;
  const [adding, setAdding] = useState(false);
  // Add route opens the sheet that adds a domain to the domain's own app, where the
  // caller may plan there: a domain whose routes all have paths takes one for the rest.
  const app = services?.find((x) => x.id === trace.serviceId);
  // Only once the environment is known, and the caller may plan there: before it
  // resolves, may can only answer for wherever the caller develops.
  const places = usePlaces();
  const resolved = trace.environmentId !== "" && !places.isPending && places.place(trace.environmentId) !== undefined;
  const mayPlan = resolved && may(ChangeService.method.proposeChange, { environment: trace.environmentId }).allowed;
  const addRoute =
    app && mayPlan ? (
      <>
        <Button size="sm" icon="plus" onClick={() => setAdding(true)}>
          <Trans>Add route</Trans>
        </Button>
        {adding ? <AddDomainSheet service={app} named={domain} onClose={() => setAdding(false)} /> : null}
      </>
    ) : null;
  if (!r) return null;
  const open = onOpenTraffic ? (
    <Button size="sm" onClick={() => onOpenTraffic(domain)}>
      <Trans>Open Traffic path</Trans>
    </Button>
  ) : null;
  const mode = trace.dnsMode;
  const address = r.privateAddress ? t`a private address` : r.address;
  // Who keeps the records says how a DNS problem is put right: Dockwell does at a
  // provider, Traffic path shows it; records you keep, you copy and set.
  const copyRecords =
    mode === TraceDnsMode.OWNER && trace.ownerRecords.length > 0 ? (
      <CopyButton text={trace.ownerRecords.join("\n")} label={t`Copy records`} copiedLabel={t`Records copied`} />
    ) : null;
  const fixDns = mode === TraceDnsMode.OWNER ? copyRecords : mode === TraceDnsMode.KEPT ? open : null;
  let fact: string;
  let consequence = "";
  let action: ReactNode = null;
  switch (r.state) {
    case TraceState.OK: {
      const servers = plural(r.ingressCount, { one: "# server", other: "# servers" });
      const replicas = plural(r.replicaCount, { one: "# replica", other: "# replicas" });
      fact = r.replicaCount > 0 ? t`Goes through ${servers} to ${replicas}` : t`Goes through ${servers}`;
      break;
    }
    case TraceState.PENDING:
      // Worded by the step still waiting: DNS, or a server's word on its replicas.
      fact =
        r.step === TraceStepKind.DNS
          ? t`Couldn't read DNS in time`
          : t`${server} didn't say in time which replicas it reaches`;
      consequence = t`The other steps are as Dockwell knows them.`;
      break;
    case TraceState.UNKNOWN:
      ({ fact, consequence } = unresolvedWords(r.step));
      break;
    default:
      ({ fact, consequence, action } = problemWords(r.problem));
  }
  function unresolvedWords(step: TraceStepKind): { fact: string; consequence: string } {
    switch (step) {
      case TraceStepKind.DNS:
        return {
          fact: trace.readAt
            ? t`Dockwell can't tell what DNS says for ${domain}.`
            : t`Dockwell hasn't read ${domain}'s DNS yet.`,
          consequence: t`The other steps are as Dockwell knows them.`,
        };
      case TraceStepKind.INGRESS:
        return {
          fact: t`Dockwell can't tell yet whether ${server} serves ${domain}.`,
          consequence: t`It looks every 5 s.`,
        };
      case TraceStepKind.CERTIFICATE:
        return {
          fact: t`${domain}'s certificate isn't issued yet.`,
          consequence: t`Visitors get a warning until it is.`,
        };
      default:
        return {
          fact: t`${server} hasn't said lately which replicas it reaches.`,
          consequence: t`The other steps are as Dockwell knows them.`,
        };
    }
  }
  function problemWords(p: TraceProblem): { fact: string; consequence: string; action: ReactNode } {
    const path = trace.path;
    switch (p) {
      case TraceProblem.DNS_NO_ANSWER:
        return {
          fact: t`DNS doesn't answer for ${domain}.`,
          consequence:
            mode === TraceDnsMode.OWNER ? t`Visitors can't find it. Set its records.` : t`Visitors can't find it.`,
          action: fixDns,
        };
      case TraceProblem.DNS_FOREIGN:
        return {
          fact: t`DNS sends ${domain} to ${address}, which isn't one of your servers.`,
          consequence: t`Some visitors' requests fail there. Remove it from ${domain}'s DNS.`,
          action: fixDns,
        };
      case TraceProblem.DNS_PROXY_DRIFT:
        return {
          fact: t`DNS answers ${domain} with ${address}, which isn't Cloudflare's.`,
          consequence: t`Dockwell's records are proxied, so visitors sent there skip the proxy. Check ${domain}'s records at Cloudflare.`,
          action: open,
        };
      case TraceProblem.DNS_NOT_INGRESS:
        return {
          fact: t`DNS sends ${domain} to ${address}, ${server}'s, which doesn't serve it.`,
          consequence: t`Visitors sent there fail. Remove it from ${domain}'s DNS.`,
          action: fixDns,
        };
      case TraceProblem.DNS_MISSING_SERVER:
        return mode === TraceDnsMode.KEPT
          ? {
              fact: t`DNS doesn't point at ${server} yet.`,
              consequence: t`Visitors reach the other servers only.`,
              action: open,
            }
          : mode === TraceDnsMode.OWNER
            ? {
                fact: t`DNS doesn't point at ${server} yet.`,
                consequence: t`Visitors reach the other servers only. Add ${address} to ${domain}'s DNS.`,
                action: copyRecords,
              }
            : {
                fact: t`DNS doesn't point ${domain} at ${server}.`,
                consequence: t`Visitors don't reach it. Point ${domain} at ${address}.`,
                action: <CopyButton text={address} label={t`Copy ${address}`} copiedLabel={t`Address copied`} />,
              };
      case TraceProblem.INGRESS_DOWN:
        return {
          fact: t`${server} is down.`,
          consequence:
            mode === TraceDnsMode.KEPT
              ? t`Visitors DNS sends there fail until its records are out, within 30 s.`
              : mode === TraceDnsMode.OWNER
                ? t`Visitors DNS sends there fail until it's back, or until you remove its address from DNS.`
                : t`Visitors can't reach ${domain} until it's back.`,
          action: <IngressFix trace={trace} />,
        };
      case TraceProblem.INGRESS_NOT_SERVING:
        return {
          fact: t`${server} doesn't serve ${domain}.`,
          consequence:
            mode === TraceDnsMode.KEPT
              ? t`Its records are out of DNS until it does.`
              : mode === TraceDnsMode.OWNER
                ? t`Visitors DNS sends there fail until it does.`
                : t`Visitors can't reach ${domain} until it does.`,
          action: <IngressFix trace={trace} />,
        };
      case TraceProblem.CERTIFICATE_WAITING_KEY: {
        const admin = may(ChangeService.method.proposeChange, { install: true }).allowed;
        return {
          fact: t`${server} is waiting for ${domain}'s certificate.`,
          consequence: t`It serves no visitors for it until it has it.`,
          action:
            trace.ownerDns && admin ? (
              <Button
                size="sm"
                onClick={() =>
                  sheet.open({
                    kind: "plan",
                    make: () => client.planFleetDomain({ domain, fleet: true, sendCertificate: r?.serverId ?? "" }),
                  })
                }
              >
                <Trans>Send {server} the certificate</Trans>
              </Button>
            ) : (
              open
            ),
        };
      }
      case TraceProblem.CERTIFICATE_NOT_TAKEN:
        return {
          fact: t`${server} hasn't taken ${domain}'s current certificate yet.`,
          consequence: t`It may still present the one before.`,
          action: open,
        };
      case TraceProblem.CERTIFICATE_EXPIRING:
        return {
          fact: t`${domain}'s certificate expires soon and hasn't renewed.`,
          consequence: t`Visitors get a warning after it expires.`,
          action: open,
        };
      case TraceProblem.ROUTE_NONE:
        return {
          fact: t`No route of ${domain} answers ${path}.`,
          consequence: t`Visitors get the proxy's not-found page there.`,
          action: addRoute,
        };
      case TraceProblem.REDIRECT_TOO_MANY:
        return {
          fact: t`${domain} redirects more than four times.`,
          consequence: t`Browsers may give up before they land.`,
          action: null,
        };
      case TraceProblem.REPLICA_NONE:
        return {
          fact: t`${server} has no replica it can reach.`,
          consequence: t`Visitors sent to ${server} get 502.`,
          action: open,
        };
      default:
        return { fact: t`A step fails.`, consequence: "", action: open };
    }
  }
  const affected = r.servers;
  const all = r.of;
  const onServers = t`on ${affected} of ${all} servers`;
  const status: Status = r.state === TraceState.OK ? "healthy" : r.state === TraceState.PROBLEM ? "down" : "unknown";
  return (
    <div className={cx("trace-result", `is-${status}`)} role="status">
      <StatusBadge status={status} label={fact} labelIsState meta={r.servers > 1 && r.of > 0 ? onServers : undefined} />
      {consequence ? <span className="trace-consequence">{consequence}</span> : null}
      {action ? <span className="trace-action">{action}</span> : null}
    </div>
  );
}

/** A down or not-serving server's own fix, in Traffic path's words. */
function IngressFix({ trace }: { trace: RequestTrace }) {
  const look = useIngressLook();
  const mayUpdate = useMayUpgradeAgents();
  const id = trace.result?.serverId ?? "";
  const ti = trace.ingress.find((i) => i.serverId === id);
  const step = ti?.steps.find((s) => s.kind === TraceStepKind.INGRESS);
  if (!ti || !step) return null;
  const l = look(
    create(TrafficIngressSchema, {
      serverId: ti.serverId,
      serverName: ti.serverName,
      healthy: false,
      problem: step.trafficProblem,
      message: step.message,
    }),
  );
  if (l.oldAgent && mayUpdate) return <UpgradeAgentLink serverIds={[id]} />;
  return <ServerStateFixButton state={l} size="sm" />;
}

function StepItem({
  icon,
  step,
  title,
  mono,
  children,
}: {
  icon: IconName;
  step: TraceStep;
  title: ReactNode;
  mono?: boolean;
  children?: ReactNode;
}) {
  return (
    <li className={cx("trace-step", `is-${statusOf(step.state)}`)}>
      <span className="trace-mark" aria-hidden="true">
        <Icon name={icon} size={14} />
      </span>
      <span className="trace-body">
        <span className={cx("trace-step-title", mono && "is-mono")}>{title}</span>
        {children}
      </span>
      <StepState state={step.state} />
    </li>
  );
}

function StepState({ state }: { state: TraceState }) {
  const { t } = useLingui();
  const word =
    state === TraceState.PROBLEM
      ? t`Fails`
      : state === TraceState.PENDING
        ? t`Still reading`
        : state === TraceState.UNKNOWN
          ? t`Can't tell`
          : state === TraceState.NOTE
            ? t({ message: "Note", context: "a trace step worth knowing that fails nothing" })
            : t`Passes`;
  return <StatusBadge className="trace-state" status={statusOf(state)} label={word} labelIsState />;
}

function DnsMeta({
  trace,
  step,
  at,
}: {
  trace: RequestTrace;
  step: TraceStep;
  at: (ts: RequestTrace["readAt"]) => string;
}) {
  const { t } = useLingui();
  const lines: string[] = [];
  const addresses = step.addresses
    .filter((a) => a.address || a.private)
    .map((a) => {
      // A private address public DNS gives reaches an install admin alone.
      const address = a.private ? t`a private address` : a.address;
      return a.serverName ? `${address} (${a.serverName})` : t`${address} (not yours)`;
    });
  if (addresses.length > 0) lines.push(addresses.join(" · "));
  if (step.state === TraceState.PENDING) lines.push(t`Still reading public DNS`);
  else if (!trace.readAt && !trace.limitedUntil) lines.push(t`Not read`);
  const readAt = at(trace.readAt);
  const after = at(trace.limitedUntil);
  if (trace.limitedUntil && !trace.readAt) {
    lines.push(t`No reading yet. Trace again after ${after}.`);
  } else if (trace.limitedUntil) {
    lines.push(t`This uses DNS as read at ${readAt}. Trace again after ${after}.`);
  } else if (trace.dnsStored && trace.readAt) {
    lines.push(t`As read at ${readAt}`);
  }
  return (
    <>
      {lines.map((l) => (
        <span key={l} className="trace-meta">
          {l}
        </span>
      ))}
    </>
  );
}

function IngressItems({ ingress }: { ingress: TraceIngress }) {
  const { t, i18n } = useLingui();
  const look = useIngressLook();
  const step = ingress.steps.find((s) => s.kind === TraceStepKind.INGRESS);
  const cert = ingress.steps.find((s) => s.kind === TraceStepKind.CERTIFICATE);
  // The agent's own words reach an install admin alone; anyone else reads what's
  // wrong from its code.
  const byCode = (() => {
    switch (step?.ingressProblem) {
      case IngressProblem.PORTS_TAKEN:
        return t`Something else holds its ports 80 or 443`;
      case IngressProblem.SUBNET_TAKEN:
        return t`Another network holds its ingress network's addresses`;
      case IngressProblem.NOT_RUNNING:
        return t`Its proxy isn't running`;
      default:
        return "";
    }
  })();
  const reason =
    step && step.state === TraceState.PROBLEM
      ? look(
          create(TrafficIngressSchema, {
            serverId: ingress.serverId,
            serverName: ingress.serverName,
            healthy: false,
            problem: step.trafficProblem,
            message: step.message,
          }),
        ).reason || byCode
      : step?.state === TraceState.UNKNOWN
        ? t`Not looked at yet`
        : "";
  const c = cert?.certificate;
  const server = ingress.serverName;
  const sharedName = c?.sharedName ?? "";
  const holder = (() => {
    switch (c?.holder) {
      case TraceCertificateHolder.FLEET:
        return t`One certificate for every server`;
      case TraceCertificateHolder.SHARED:
        return sharedName ? t`Shared certificate ${sharedName}` : t`A shared certificate`;
      case TraceCertificateHolder.SERVER:
        return t`${server}'s own certificate`;
      case TraceCertificateHolder.PROXY:
        return t`${server}'s proxy gets it`;
      case TraceCertificateHolder.CUSTOM:
        return t`Uploaded for the route`;
      default:
        return t`No certificate`;
    }
  })();
  const day = c?.notAfter
    ? new Intl.DateTimeFormat(i18n.locale, { dateStyle: "medium" }).format(timestampDate(c.notAfter))
    : "";
  const expires = day ? t`Expires ${day}` : "";
  const key = c?.held
    ? !c.approved
      ? t`Key waits for an admin`
      : !c.delivered
        ? t`Key not taken yet`
        : t`Key taken`
    : "";
  return (
    <>
      {step ? (
        <StepItem icon="network" step={step} title={ingress.serverName}>
          {[ingress.region, ingress.addresses.join(" · ")].filter(Boolean).length > 0 ? (
            <span className="trace-meta">
              {[ingress.region, ingress.addresses.join(" · ")].filter(Boolean).join(" · ")}
            </span>
          ) : null}
          {reason ? <span className="trace-reason">{reason}</span> : null}
        </StepItem>
      ) : null}
      {cert ? (
        <StepItem icon="lock" step={cert} title={t`Certificate`}>
          <span className="trace-meta">{[holder, expires, key].filter(Boolean).join(" · ")}</span>
          {c && c.names.length > 0 ? <span className="trace-meta trace-mono">{c.names.join(", ")}</span> : null}
        </StepItem>
      ) : null}
    </>
  );
}

function RouteMeta({ route, step, plain }: { route: TraceRoute | undefined; step: TraceStep; plain: boolean }) {
  const { t } = useLingui();
  if (!route) return null;
  const lines: string[] = [];
  const { redirectTo: to, redirectStatus: status, hostPort: port, service, project, environment } = route;
  const perMinute = route.requestsPerMinute;
  if (plain) lines.push(t`Plain HTTP goes on to HTTPS first, with 308`);
  if (route.redirectTo) lines.push(t`Redirects to ${to} with ${status}`);
  else if (route.hostPort) lines.push(t`To port ${port} on its server`);
  else if (route.service) lines.push(t`To ${service} in ${project} / ${environment}`);
  if (route.signIn) lines.push(t`Asks visitors to sign in first`);
  if (route.allow) lines.push(t`Answers only listed addresses; other visitors get 403`);
  if (route.requestsPerMinute) lines.push(t`At most ${perMinute} requests a minute per visitor`);
  return (
    <>
      {lines.map((l) => (
        <span key={l} className={cx("trace-meta", step.state === TraceState.NOTE && "is-note")}>
          {l}
        </span>
      ))}
    </>
  );
}

function HopLine({ hop }: { hop: TraceHop }) {
  const { t } = useLingui();
  const to = hop.route?.redirectTo ?? "";
  const service = hop.route?.service ?? "";
  const where = hop.route?.redirectTo ? t`redirects to ${to}` : hop.route?.service ? t`to ${service}` : "";
  const stop =
    hop.stopped === TraceProblem.REDIRECT_ELSEWHERE
      ? t`not followed: not one of your domains`
      : hop.stopped === TraceProblem.REDIRECT_TOO_MANY
        ? t`not followed: more than four redirects`
        : hop.stopped === TraceProblem.ROUTE_NONE
          ? t`no route answers there`
          : "";
  return (
    <span className="trace-meta trace-hop">
      <Icon name="external" size={12} /> <span className="trace-mono">{hop.url}</span>{" "}
      {[where, stop].filter(Boolean).join(" · ")}
    </span>
  );
}

function ReplicaItem({ ingress }: { ingress: TraceIngress }) {
  const { t, i18n } = useLingui();
  const saidAt = ingress.statusReadAt ? formatMoment(timestampDate(ingress.statusReadAt), i18n.locale) : "";
  const server = ingress.serverName;
  const step = ingress.steps.find((s) => s.kind === TraceStepKind.REPLICA);
  if (!step) return null;
  const path = (r: TraceReplica) => {
    if (r.local) return t`on ${server} itself`;
    switch (r.meshPath) {
      case "relay":
        return t`over the private network, by relay`;
      case "tailscale":
        return t`over the private network, by Tailscale`;
      case "public_ipv6":
        return t`over the private network, IPv6`;
      case "public_ipv4":
        return t`over the private network, IPv4`;
      default:
        return t`over the private network`;
    }
  };
  const how =
    step.balancing === TrafficBalancing.STICKY
      ? t`Back to the replica that served a visitor, else the fewest connections`
      : t`The fewest connections, in the same region first`;
  return (
    <StepItem icon="service" step={step} title={t`Replicas`}>
      <span className="trace-meta">{how}</span>
      {step.state === TraceState.UNKNOWN && ingress.statusReadAt === undefined ? (
        <span className="trace-meta">{t`${server} hasn't said which replicas it reaches`}</span>
      ) : step.state === TraceState.UNKNOWN && saidAt ? (
        <span className="trace-meta">{t`As ${server} said at ${saidAt}, over 30 s ago`}</span>
      ) : null}
      {step.replicas.length > 0 ? (
        <ul className="trace-replicas">
          {step.replicas.map((r) => (
            <li key={`${r.service}@${r.serverId}`}>
              <StatusBadge status={r.healthy ? "healthy" : "down"} label={r.serverName} />
              <span className="trace-meta">
                {[path(r), r.address, plural(r.inFlight, { one: "# connection", other: "# connections" })]
                  .filter(Boolean)
                  .join(" · ")}
              </span>
            </li>
          ))}
        </ul>
      ) : null}
      {step.problem === TraceProblem.REPLICA_RELAY ? (
        <span className="trace-reason">{t`Requests over a relay take longer.`}</span>
      ) : null}
    </StepItem>
  );
}

/** What a computed trace can't know, in one line. */
function Unknowns({ trace }: { trace: RequestTrace }) {
  const { t, i18n } = useLingui();
  const whatReaches = (server: string, since: RequestTrace["readAt"]) => {
    if (!since) return t`what ${server} reaches now`;
    const at = formatMoment(timestampDate(since), i18n.locale);
    return t`what ${server} reaches now, as it last said at ${at}`;
  };
  const words = trace.unknowns
    .map((u) => {
      switch (u.kind) {
        case TraceUnknownKind.WHICH_REPLICA:
          return t`which replica a request gets`;
        case TraceUnknownKind.APP_ANSWER:
          return t`what the app answers`;
        case TraceUnknownKind.PRESENTED_CERTIFICATE:
          return t`which certificate a server presents`;
        case TraceUnknownKind.STALE_STATUS:
          return whatReaches(u.serverName, u.since);
        case TraceUnknownKind.DNS_INCONCLUSIVE:
          return t`what DNS says, as its servers disagree`;
        case TraceUnknownKind.DNS_NOT_READ:
          return t`what DNS says now`;
        default:
          return "";
      }
    })
    .filter(Boolean);
  if (words.length === 0) return null;
  const list = new Intl.ListFormat(i18n.locale, { type: "conjunction" }).format(words);
  return (
    <p className="trace-unknowns">
      <Trans>Can't tell from here: {list}.</Trans>
    </p>
  );
}
