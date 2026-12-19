// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  ChangeState,
  ConnectionReach,
  ConnectionService,
  type DrainInfo,
  type DrainSeries,
  DrainService,
  type DrainStatus,
  LinkKind,
  Role,
} from "@dockwell/api";
import { Advanced, Button, SelectField, Sheet, StatusBadge, Switch, TextField } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useMemo, useState } from "react";
import { sentence } from "../../lib/errors";
import { formatDrainPace } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { useServices } from "../apps/useServices";
import { useWorkloadControls } from "../apps/workload";
import { useMay } from "../auth/may";
import { useSignedIn } from "../auth/useAuthState";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useConnections } from "../connections/useConnections";
import { useAllResources } from "../projects/useProjects";
import { useSharedFleetView } from "../servers/useFleet";
import "../connections/Connections.css";
import { customMetricWords, seriesWords } from "./series";

export function useDrainList() {
  const may = useMay();
  const allowed = may(DrainService.method.listDrains).allowed;
  const query = useQuery(DrainService.method.listDrains, {}, { enabled: allowed, refetchInterval: 30000 });
  return {
    allowed,
    count: allowed ? query.data?.drains.length : 0,
    rows: query.data?.drains ?? [],
    refresh: query.refetch,
  };
}
function deliveryState(s: DrainStatus) {
  if (s.code !== "sending" && s.code !== "api" && s.code !== "managed_rebuilt") return s.code;
  if (s.growing || s.behindBytes > 0n) return "behind";
  // Metrics have states of their own beside the logs' (ADR 0141 slice 2).
  const metrics = s.metrics?.code;
  if (metrics && metrics !== "sending") return metrics;
  if (s.clockSkewSeconds !== 0n) return "skew";
  return s.code === "managed_rebuilt" ? s.code : "sending";
}

function tone(code: string) {
  if (code === "sending") return "healthy";
  if (
    [
      "behind",
      "pruned",
      "waiting",
      "paused",
      "expired",
      "held",
      "empty",
      "no_cgroup",
      "lost",
      "skew",
      "rejected",
      "no_journal",
      "no_ingress",
      "unmanaged_limit",
      "managed_rebuilt",
    ].includes(code)
  )
    return "degraded";
  return "down";
}

/** A server's own sources, which a drain for every project reads on the servers it names (ADR 0141 slice 4a). */
const serverSources = ["dockwell-logs", "system-log", "unmanaged-logs", "access-logs"] as const;

/** What a drain sends: logs, metrics, or both. */
function sends(sources: readonly string[] | undefined) {
  const list = sources?.length ? sources : ["container-logs"];
  return {
    logs: list.some((s) => s === "container-logs" || (serverSources as readonly string[]).includes(s)),
    metrics: list.some((s) => s.endsWith("-metrics")),
  };
}

function Health({ row, server, manage }: { row: DrainInfo; server?: string; manage?: () => void }) {
  const { t, i18n } = useLingui();
  const time = useTimeWords();
  const fleet = useSharedFleetView();
  const { restart } = useWorkloadControls();
  const may = useMay();
  const [rotate, setRotate] = useState(false);
  const [pick, setPick] = useState<string>();
  const statuses = row.servers.filter((s) => !server || s.server === server);
  const problems = statuses.filter((s) => deliveryState(s) !== "sending");
  const problem =
    row.held || row.spec?.paused ? undefined : (problems.find((s) => tone(deliveryState(s)) === "down") ?? problems[0]);
  const code = row.held
    ? "held"
    : row.spec?.paused
      ? "paused"
      : !statuses.length
        ? "empty"
        : problem
          ? deliveryState(problem)
          : "sending";
  const state = () => {
    switch (code) {
      case "held":
        return t`Review changes`;
      case "paused":
        return t`Paused`;
      case "empty":
        return t`No service runs on its servers yet`;
      case "key":
        return t`Key refused`;
      case "mask":
        return t`Can't mask its secrets`;
      case "unbound":
        return t`Not linked to a deploy`;
      case "ambiguous":
        return t`Several containers claim these logs`;
      case "waiting":
        return t`Waiting for the server`;
      case "checkpoint":
        return t`Can't save its log position`;
      case "expired":
        return t`Server authorization expired`;
      case "gap":
        return row.kind === "Syslog" ? t`Some lines may not have arrived` : t`Some lines were lost to rotation`;
      case "pruned": {
        const when = i18n.date(Number(problem?.sources[0]?.gapEnd ?? 0n) * 1000, {
          dateStyle: "medium",
          timeStyle: "short",
        });
        return plural(Number(problem?.sources[0]?.gaps ?? 0n), {
          one: `# record expired after 30 days. Last loss: ${when}`,
          other: `# records expired after 30 days. Last loss: ${when}`,
        });
      }
      case "too_old":
        return t`Records were too old for Datadog`;
      case "journal_gap":
        return t`Some lines were lost to a journal vacuum`;
      case "no_journal":
        return t`No system log to read`;
      case "no_ingress":
        return t`No ingress to log`;
      case "unmanaged_limit":
        return t`Reads the first 32 containers by name`;
      case "managed_full":
        return t`Managed container list full. Unmasked logs on hold. Remove unused containers in the server terminal`;
      case "managed_read":
        return t`Can't read the managed container list. Unmasked logs on hold. The agent will retry automatically`;
      case "managed_rebuilt":
        return t`Managed container list rebuilt. Unmanaged containers already present send no logs. Recreate them to include them.`;
      case "managed_adoptions":
        return t`Adoption record unavailable. Unmasked logs on hold. Check the agent's storage`;
      case "managed_save":
        return t`Can't save the managed container list. Unmasked logs on hold. Restore write access in the server terminal`;
      case "policy":
        return t`Network policy blocks delivery`;
      case "limit":
        return t`Memory or reader limit reached`;
      case "blocked":
        return t`Destination did not acknowledge delivery`;
      case "loki_blocked":
        return t`Loki stopped accepting logs`;
      case "unreadable":
        return t`Can't read these logs`;
      case "docker":
        return t`Docker logs are unavailable`;
      case "behind":
        return t`Behind by ${time.span(Number(problem?.behindSeconds ?? 0n) * 1000)}`;
      case "no_cgroup":
        return t`Needs cgroup v2`;
      case "lost":
        return plural(Number(problem?.metrics?.lostMinutes ?? 0n), {
          one: "Lost # minute of metrics",
          other: "Lost # minutes of metrics",
        });
      case "skew": {
        const skew = Number(problem?.clockSkewSeconds ?? 0n);
        const span = time.span(Math.abs(skew) * 1000);
        return skew > 0 ? t`Clock ${span} ahead` : t`Clock ${span} behind`;
      }
      case "rejected":
        return t`Destination rejected some records`;
      case "sending":
        return t`Sending`;
      default:
        return t`Destination unreachable`;
    }
  };
  const words = state();
  const name = problem && statuses.length > 1 ? fleet?.servers?.find((s) => s.id === problem.server)?.name : undefined;
  const label = name ? t`${words} on ${name}` : words;
  const more = problem && problems.length > 1 ? t`+${problems.length - 1} more` : undefined;
  const needsDeploy = ["mask", "unbound", "ambiguous"].includes(code);
  const services = row.spec?.allow.filter((a) => problem && a.servers.includes(problem.server)) ?? [];
  const only = services.length === 1 ? services[0] : undefined;
  const selected = services.find((s) => s.service === pick);
  const redeploy = (s: (typeof services)[number]) => {
    setPick(undefined);
    restart(s.service, undefined, t`Redeploy ${s.serviceName}`);
  };
  const connection = row.spec?.connection;
  return (
    <div className="drain-health">
      <StatusBadge status={tone(code)} label={label} meta={more} labelIsState />
      {code === "key" && connection ? (
        <Button
          size="sm"
          variant="secondary"
          {...may(ChangeService.method.proposeChange, { install: true }).off}
          onClick={() => setRotate(true)}
        >
          <Trans>Change key</Trans>
        </Button>
      ) : null}
      {rotate && connection ? <ChangeKey name={connection} onClose={() => setRotate(false)} /> : null}
      {needsDeploy && services.length ? (
        <Button variant="secondary" size="sm" onClick={() => (only ? redeploy(only) : setPick(""))}>
          <Trans>Redeploy</Trans>
        </Button>
      ) : null}
      {pick !== undefined && needsDeploy ? (
        <Sheet
          open
          title={t`Redeploy`}
          onClose={() => setPick(undefined)}
          footer={
            <Button variant="primary" disabled={!selected} onClick={() => selected && redeploy(selected)}>
              <Trans>Redeploy</Trans>
            </Button>
          }
        >
          <SelectField
            label={t`Service`}
            value={pick}
            onChange={(e) => setPick(e.target.value)}
            options={[
              { value: "", label: t`Choose a service` },
              ...services.map((s) => ({
                value: s.service,
                label: [s.projectName, s.environmentName, s.serviceName].filter(Boolean).join(" / "),
              })),
            ]}
          />
        </Sheet>
      ) : null}
      {problem &&
      [
        "skew",
        "no_cgroup",
        "no_journal",
        "no_ingress",
        "unmanaged_limit",
        "managed_full",
        "managed_read",
        "managed_rebuilt",
        "managed_adoptions",
        "managed_save",
      ].includes(code) ? (
        <RouterButtonLink to="/servers/$serverId" params={{ serverId: problem.server }} size="sm">
          <Trans>Show server</Trans>
        </RouterButtonLink>
      ) : null}
      {problem?.server && code === "checkpoint" ? (
        <RouterButtonLink to="/servers/$serverId" params={{ serverId: problem.server }} size="sm">
          <Trans>Check storage</Trans>
        </RouterButtonLink>
      ) : null}
      {manage &&
      problem &&
      ["behind", "pruned", "journal_gap", "gap"].includes(code) &&
      (problem.behindBytes > 0n || problem.growing) ? (
        <Button size="sm" variant="secondary" onClick={manage}>
          <Trans>Raise pace</Trans>
        </Button>
      ) : null}
      {manage ? (
        <Button size="sm" variant="secondary" onClick={manage}>
          <Trans>Manage</Trans>
        </Button>
      ) : null}
    </div>
  );
}

/** The edit that replaces a connection's key, by its kind: the rest stays as saved. */
function keyEdit(kind: LinkKind | undefined, header: string, key: string, secret: string) {
  switch (kind) {
    case LinkKind.LOKI:
      return { loki: { password: key } };
    case LinkKind.DATADOG:
      return { datadog: { apiKey: key } };
    case LinkKind.SYSLOG:
      return { syslog: { token: key } };
    case LinkKind.HTTPS_JSON:
      // Whichever secrets it has: the header's value, the signing secret, or both.
      return { httpsJson: { value: key, secret } };
    default:
      return { otlp: { headers: [{ name: header, value: key }] } };
  }
}

function ChangeKey({ name, onClose }: { name: string; onClose: () => void }) {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const list = useConnections();
  const saved = list.data?.connections.find((c) => c.name === name);
  const [password, setPassword] = useState("");
  const [header, setHeader] = useState("");
  const [secret, setSecret] = useState("");
  const kind = saved?.kind;
  // A JSON lines connection asks for the secrets it has; every other kind for its key.
  const jsonLines = kind === LinkKind.HTTPS_JSON;
  const asksKey = !jsonLines || !!saved?.drainHeader;
  const asksSecret = jsonLines && !!saved?.drainSigns;
  const typed = (asksKey && !!password) || (asksSecret && !!secret);
  const review = () => {
    if (!saved?.revision || !saved.endpoint) return;
    sheet.open({
      kind: "propose",
      summary: t`Change the connection ${name}`,
      edits: [
        {
          resource: { kind: "connection", name },
          baseRevision: saved.revision,
          spec: { kind: { case: "connection", value: keyEdit(kind, header, password, secret) } },
        },
      ],
      onClose: (change) => {
        if (change?.state === ChangeState.APPLIED) {
          void list.refetch();
          onClose();
        }
      },
    });
  };
  const label = () => {
    switch (kind) {
      case LinkKind.LOKI:
        return t`Password or token`;
      case LinkKind.DATADOG:
        return t`API key`;
      case LinkKind.SYSLOG:
        return t`Source token`;
      default:
        return t`Header value`;
    }
  };
  return (
    <Sheet
      open
      title={t`Change key`}
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" onClick={review} disabled={!typed || !saved?.revision || !saved.endpoint}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <div className="connection-sheet">
        <strong>{name}</strong>
        <span className="settings-meta">{saved?.endpoint}</span>
        {saved && kind === LinkKind.OTLP ? (
          <TextField
            label={t`Header name`}
            hint={t`Required when the connection has more than one header.`}
            value={header}
            onChange={(e) => setHeader(e.target.value)}
          />
        ) : null}
        {asksKey ? (
          <TextField
            type="password"
            autoComplete="off"
            label={label()}
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
        ) : null}
        {asksSecret ? (
          <TextField
            type="password"
            autoComplete="off"
            label={t`Signing secret`}
            value={secret}
            onChange={(e) => setSecret(e.target.value)}
          />
        ) : null}
        <p className="settings-meta">
          <Trans>Review each log drain after changing the key to resume sending.</Trans>
        </p>
      </div>
    </Sheet>
  );
}

export function ServerDrains({ server }: { server: string }) {
  const { rows } = useDrainList();
  const here = rows.filter((d) => d.servers.some((s) => s.server === server));
  const worst =
    here.find((d) => d.held || d.servers.some((s) => s.server === server && deliveryState(s) !== "sending")) ?? here[0];
  return worst ? (
    <div className="integrations-head">
      <Trans>Log destinations ({here.length})</Trans>
      <Health row={worst} server={server} />
    </div>
  ) : null;
}
export function Drains({ app, sentTo, query = "" }: { app?: string; sentTo?: string[] | undefined; query?: string }) {
  const { t } = useLingui();
  const { allowed, rows, refresh } = useDrainList();
  const [open, setOpen] = useState<{ editing?: DrainInfo }>();
  const matching = rows.filter((d) =>
    app
      ? d.spec?.allow.some((a) => a.service === app)
      : [d.name, d.host, d.kind].join(" ").toLowerCase().includes(query.toLowerCase()),
  );
  const first = matching[0];
  const add = (
    <Button size="sm" variant="ghost" icon="plus" onClick={() => setOpen({})}>
      <Trans>Add drain</Trans>
    </Button>
  );
  return (
    <>
      {app ? (
        <div className="integrations-head">
          {sentTo?.length ? (
            <span>
              <Trans>Sent to {sentTo.join(", ")}</Trans>
            </span>
          ) : null}
          {allowed ? (
            first ? (
              <Button variant="ghost" size="sm" onClick={() => setOpen({ editing: first })}>
                <Trans>Log drains</Trans>
              </Button>
            ) : (
              add
            )
          ) : null}
        </div>
      ) : allowed ? (
        <section data-cards="2" className="integrations-section log-drains" aria-label={t`Log and metric drains`}>
          <div className="integrations-head">
            <h2 className="dw-text-heading">
              <Trans>Log and metric drains</Trans>
            </h2>
            {add}
          </div>
          {matching.map((row) => {
            const own = row.spec?.sources ?? [];
            const meta = [
              row.kind,
              row.host,
              !own.length || own.includes("container-logs") ? t`Logs` : "",
              sends(row.spec?.sources).metrics ? t`Metrics` : "",
              own.includes("dockwell-logs") ? t`Dockwell's own logs` : "",
              own.includes("system-log") ? t`System log` : "",
              own.includes("unmanaged-logs") ? t`Containers Dockwell didn't make` : "",
              own.includes("access-logs") ? t`Access logs` : "",
              own.includes("activity") ? t`Activity` : "",
              own.includes("audit-log") ? t`Audit log` : "",
              [...new Set(row.spec?.allow.map((a) => a.projectName))].join(", "),
              row.spec?.servers.length
                ? row.spec.serverSelector || plural(row.spec.servers.length, { one: "# server", other: "# servers" })
                : "",
            ]
              .filter(Boolean)
              .join(" · ");
            return (
              <div className="drain-row" key={row.id}>
                <div className="drain-meta">
                  <strong title={row.name}>{row.name}</strong>
                  <span className="settings-meta" title={meta}>
                    {meta}
                  </span>
                  {!row.held &&
                  !row.spec?.paused &&
                  (row.kind === "Syslog" || row.servers.some((s) => s.code === "api")) ? (
                    <span className="settings-meta">
                      · <Trans>best effort</Trans>
                    </span>
                  ) : null}
                </div>
                <Health row={row} manage={() => setOpen({ editing: row })} />
              </div>
            );
          })}
        </section>
      ) : null}
      {open ? (
        <DrainSheet
          app={app}
          editing={open.editing}
          pair={pairedDrain(open.editing, rows)}
          onClose={() => {
            setOpen(undefined);
            void refresh();
          }}
        />
      ) : null}
    </>
  );
}

const presets = [256 << 10, 1 << 20, 4 << 20];
/** What a provider's form fills: the kind of connection, and its defaults. */
type Template = {
  id: string;
  label: string;
  kind: "loki" | "otlp" | "datadog" | "syslog" | "https_json";
  url?: string;
  header?: string;
  host?: string;
  port?: number;
  tokenElement?: string;
  tokenParam?: string;
};
const templates: Template[] = [
  { id: "loki", label: "Loki", kind: "loki" },
  { id: "grafana", label: "Grafana Cloud · Loki", kind: "loki" },
  { id: "otlp", label: "OTLP · HTTP", kind: "otlp", header: "Authorization" },
  { id: "otlp-grpc", label: "OTLP · gRPC", kind: "otlp", header: "Authorization" },
  { id: "grafana-otlp", label: "Grafana Cloud · OTLP", kind: "otlp", header: "Authorization" },
  {
    id: "honeycomb",
    label: "Honeycomb",
    kind: "otlp",
    url: "https://api.honeycomb.io/v1/logs",
    header: "x-honeycomb-team",
  },
  { id: "newrelic", label: "New Relic", kind: "otlp", url: "https://otlp.nr-data.net/v1/logs", header: "api-key" },
  { id: "axiom", label: "Axiom", kind: "otlp", url: "https://api.axiom.co/v1/logs", header: "Authorization" },
  { id: "datadog", label: "Datadog", kind: "datadog" },
  { id: "syslog", label: "Syslog over TLS", kind: "syslog", port: 6514 },
  {
    id: "betterstack",
    label: "Better Stack",
    kind: "syslog",
    host: "in.logs.betterstack.com",
    port: 6514,
    tokenElement: "logtail@11993",
    tokenParam: "source_token",
  },
  { id: "papertrail", label: "Papertrail", kind: "syslog" },
  { id: "jsonl", label: "JSON lines", kind: "https_json", header: "Authorization" },
];
const datadogSites = [
  { value: "datadoghq.com", label: "US1 · datadoghq.com" },
  { value: "us3.datadoghq.com", label: "US3 · us3.datadoghq.com" },
  { value: "us5.datadoghq.com", label: "US5 · us5.datadoghq.com" },
  { value: "datadoghq.eu", label: "EU · datadoghq.eu" },
  { value: "ap1.datadoghq.com", label: "AP1 · ap1.datadoghq.com" },
  { value: "ap2.datadoghq.com", label: "AP2 · ap2.datadoghq.com" },
  { value: "ddog-gov.com", label: "US1-FED · ddog-gov.com" },
];
const linkKinds = {
  loki: LinkKind.LOKI,
  otlp: LinkKind.OTLP,
  datadog: LinkKind.DATADOG,
  syslog: LinkKind.SYSLOG,
  https_json: LinkKind.HTTPS_JSON,
} as const;
/** The kinds a drain sends to, and of those the ones that take metrics. */
const drainKinds: LinkKind[] = Object.values(linkKinds);
const metricKinds: LinkKind[] = [LinkKind.OTLP, LinkKind.DATADOG, LinkKind.HTTPS_JSON];

function splitName(name: string, suffix: string) {
  return name.slice(0, 63 - suffix.length).replace(/-+$/, "") + suffix;
}

function isControl(row: DrainInfo) {
  return row.spec?.sources.some((s) => s === "activity" || s === "audit-log") ?? false;
}

// Pair only visible halves on the same connection. Truncation can make a
// generated name ambiguous, in which case each row keeps its own controls.
function pairedDrain(row: DrainInfo | undefined, rows: DrainInfo[]) {
  if (!row?.spec?.connection) return;
  const matches = (a: DrainInfo) =>
    rows.filter(
      (b) =>
        a.scope === b.scope &&
        a.spec?.connection === b.spec?.connection &&
        isControl(a) !== isControl(b) &&
        (b.name === splitName(a.name, isControl(a) ? "-apps" : "-events") ||
          a.name === splitName(b.name, isControl(b) ? "-apps" : "-events")),
    );
  const peers = matches(row);
  if (peers.length === 1 && peers[0] && matches(peers[0]).length === 1) return peers[0];
}

function DrainSheet({
  app,
  editing,
  pair,
  onClose,
}: {
  app: string | undefined;
  editing: DrainInfo | undefined;
  pair: DrainInfo | undefined;
  onClose: () => void;
}) {
  const { t, i18n } = useLingui();
  const may = useMay();
  const sheet = useChangeSheet();
  const ownWords: Record<(typeof serverSources)[number], { label: string; hint: string }> = {
    "dockwell-logs": { label: t`Dockwell's own logs`, hint: t`The agent and the control plane` },
    "system-log": { label: t`System log`, hint: t`The journal, or /var/log/messages` },
    "unmanaged-logs": {
      label: t`Containers Dockwell didn't make`,
      hint: t`Logs go unmasked. Only containers Dockwell has never managed qualify.`,
    },
    "access-logs": { label: t`Access logs`, hint: t`A line for each request to the ingress` },
  };
  const transport = useTransport();
  const api = useMemo(() => createClient(DrainService, transport), [transport]);
  const links = useMemo(() => createClient(ConnectionService, transport), [transport]);
  const resources = useAllResources().data ?? [];
  const projects = resources.filter((r) => r.resource?.kind === "project");
  const services = useServices().data ?? [];
  const projectOf = (environment: string | undefined) =>
    resources.find((r) => r.id === environment)?.resource?.scope ?? "";
  const appProject = projectOf(services.find((s) => s.id === app)?.resource?.scope);
  const org = projects[0]?.resource?.scope ?? "";
  const install = may(ChangeService.method.proposeChange, { install: true });
  const [picked, pick] = useState<string>();
  const project =
    picked ??
    editing?.scope ??
    (app ? appProject : install.allowed && projects.length > 1 ? org : (projects[0]?.id ?? ""));
  // Freeze both base revisions when opening, even if the list refreshes.
  const [peer] = useState(pair);
  const controlFirst = !!editing && isControl(editing);
  const agent = controlFirst ? peer : editing;
  const history = controlFirst ? editing : peer;
  const [selected, select] = useState<string[] | undefined>(agent?.spec?.allow.map((a) => a.service));
  const offered = services.filter((s) => s.id && (project === org || projectOf(s.resource?.scope) === project));
  const ids = selected ?? offered.map((s) => s.id);
  const selectedServices = offered
    .filter((s) => ids.includes(s.id))
    .map((s) => ({ service: s.id, environment: s.resource?.scope ?? "" }));
  const listed = useConnections();
  const destinations = (listed.data?.connections ?? []).filter((c) => drainKinds.includes(c.kind));
  const [name, setName] = useState(editing?.name ?? "app-logs");
  const [connection, choose] = useState(editing?.spec?.connection ?? "");
  const [newName, setNewName] = useState("log-store");
  const [template, setTemplate] = useState("loki");
  const [url, setURL] = useState("");
  const [tenant, setTenant] = useState("");
  const [user, setUser] = useState("");
  const [password, setPassword] = useState("");
  const [header, setHeader] = useState("");
  const [site, setSite] = useState("datadoghq.com");
  const [host, setHost] = useState("");
  const [port, setPort] = useState(6514);
  const [ca, setCA] = useState("");
  const [secret, setSecret] = useState("");
  const [level, setLevel] = useState(agent?.spec?.minLevel ?? "info");
  const saved0 = agent?.spec?.sources ?? [];
  const savedControl = history?.spec?.sources ?? [];
  const owner = useSignedIn()?.user?.role === Role.OWNER;
  const [activity, setActivity] = useState(savedControl.includes("activity"));
  const [audit, setAudit] = useState(savedControl.includes("audit-log"));
  const [sendLogs, setSendLogs] = useState(
    !editing || (!!agent && !saved0.length) || saved0.includes("container-logs"),
  );
  // The metric sources picked here; until the switch is touched, what's saved
  // stays as it is, so an edit of pace never sends more than before.
  const [metricChoice, setMetricChoice] = useState<string[]>();
  // A server's own sources, and the servers they're read on: every server, or
  // those a label selector matches, resolved by the plan.
  const [ownSources, setOwnSources] = useState<string[]>(
    saved0.filter((s) => (serverSources as readonly string[]).includes(s)),
  );
  // The servers a server's own sources are read on: those the drain reads now
  // ("saved"), every server, or those a selector matches, each resolved by the
  // plan. A saved drain shows what it reads, never what it would read anew.
  const savedServers = agent?.spec?.servers ?? [];
  const initialSelector = agent?.spec?.serverSelector || (savedServers.length ? "saved" : "*");
  const [selector, setSelector] = useState(initialSelector);
  const [queryStrings, setQueryStrings] = useState(agent?.spec?.queryStrings ?? false);
  const [clientAddresses, setClientAddresses] = useState(agent?.spec?.clientAddresses || "masked");
  const fleet = useSharedFleetView()?.servers ?? [];
  const selectors = [...new Set(fleet.flatMap((s) => s.labels ?? []))].sort();
  const [series, setSeries] = useState<DrainSeries>();
  const [pace, setPace] = useState(editing?.spec?.pace ?? 1048576);
  const [custom, setCustom] = useState(!presets.includes(pace));
  const [detected, detect] = useState(false);
  const [override, setOverride] = useState(editing?.spec?.privateDestination ?? false);
  const privateDestination = detected || override;
  const [checked, setChecked] = useState("");
  const [again, retry] = useState(0);
  const picked0 = templates.find((v) => v.id === template) ?? templates[0];
  const form = picked0?.kind ?? "loki";
  const loki = form === "loki";
  // Metrics go to OTLP, Datadog and JSON lines, and are on by default there,
  // but for Datadog, which bills each series: there, server metrics alone for
  // every project, and container metrics only when asked (ADR 0141 section 7).
  const chosen = connection ? destinations.find((c) => c.name === connection) : undefined;
  const kind = connection ? chosen?.kind : linkKinds[form];
  const takesMetrics = kind !== undefined && metricKinds.includes(kind);
  // What turning metrics on sends, and what's on before anyone asks.
  const metricsOn = project === org ? ["container-metrics", "host-metrics"] : ["container-metrics"];
  const metricDefaults = kind === LinkKind.DATADOG ? metricsOn.filter((s) => s === "host-metrics") : metricsOn;
  const metricSources = takesMetrics
    ? (metricChoice ?? (editing ? saved0.filter((s) => s.endsWith("-metrics")) : metricDefaults)).filter(
        (s) => s !== "host-metrics" || project === org,
      )
    : [];
  const metrics = metricSources.length > 0;
  const askedFor = metricChoice !== undefined || !!editing;
  const forEvery = org !== "" && project === org;
  const own = forEvery ? ownSources : [];
  const sources = [...(sendLogs ? ["container-logs"] : []), ...metricSources, ...own];
  const control = forEvery ? [...(activity ? ["activity"] : []), ...(audit ? ["audit-log"] : [])] : [];
  const mixed = control.length > 0 && sources.length > 0;
  // Apps' services only while the drain sends an app's logs or metrics.
  const apps = sendLogs || metrics;
  const allow = apps ? selectedServices : [];
  const onServers = own.length > 0;
  const access = own.includes("access-logs");
  // A saved drain's servers stay as the plan resolved them while its selector does.
  const matchingServers = (sel: string) =>
    sel === "saved"
      ? savedServers.map((s) => s.server)
      : sel === "*"
        ? fleet.map((s) => s.id)
        : fleet.filter((s) => sel.split(" ").every((term) => s.labels?.includes(term))).map((s) => s.id);
  const matching = (sel: string) => matchingServers(sel).length;
  // What the plan is given: a selector, or the servers it reads now, or
  // neither, for every server now.
  const serverSelector = selector === "saved" || selector === "*" ? "" : selector;
  const servers = selector === "saved" ? savedServers : [];
  // A check names its servers when the scope is a list: the saved one, or
  // every server now in place of one, never neither for a drain that lists
  // them, which would read as every server.
  const savedList = !!agent && savedServers.length > 0 && !agent.spec?.serverSelector;
  const checkServersJSON = JSON.stringify(
    selector === "saved" || (selector === "*" && savedList) ? matchingServers(selector) : [],
  );
  const sourcesJSON = JSON.stringify(sources.length ? sources : control);
  const controlJSON = JSON.stringify(control);
  const savedSourcesJSON = JSON.stringify(sources.length ? saved0 : savedControl);
  // A saved drain is checked as saved only while its services are; a change
  // of them is checked as the form, so the estimate follows it.
  const sameServices =
    JSON.stringify(allow.map((a) => a.service).sort()) ===
    JSON.stringify((agent?.spec?.allow ?? []).map((a) => a.service).sort());
  const fields = useMemo(() => {
    switch (form) {
      case "loki":
        return { loki: { url, user, password, tenant } };
      case "datadog":
        return { datadog: { site, apiKey: password } };
      case "syslog":
        return {
          syslog: {
            host,
            port,
            ca,
            token: picked0?.tokenElement ? password : "",
            tokenElement: picked0?.tokenElement ?? "",
            tokenParam: picked0?.tokenParam ?? "",
          },
        };
      case "https_json":
        return { httpsJson: { url, header: password ? header : "", value: password, secret } };
      default:
        return {
          otlp: {
            url,
            headers: password ? [{ name: header, value: password }] : [],
            protocol: template === "otlp-grpc" ? "grpc" : "",
          },
        };
    }
  }, [form, url, user, password, tenant, header, template, site, host, port, ca, secret, picked0]);
  // A typed connection is checked once it says where it goes.
  const typed = form === "datadog" ? !!password : form === "syslog" ? !!host && port > 0 : url.startsWith("https://");
  const allowed = may(DrainService.method.checkDrain).allowed;
  // A check goes through a server the drain reads from.
  const from =
    (apps ? offered.flatMap((s) => (ids.includes(s.id) ? s.deployments.map((d) => d.serverId) : [])) : [])[0] ??
    (onServers ? matchingServers(selector)[0] : undefined) ??
    "";
  const scopeJSON = JSON.stringify(allow);
  // A saved drain is checked as saved only while its servers are as saved.
  const sameSelector = selector === initialSelector;
  const id = sources.length ? agent?.id : history?.id;
  const saved = editing?.spec?.connection;
  const canCheck = may(ConnectionService.method.checkConnection).allowed;
  useEffect(() => {
    detect(false);
    setSeries(undefined);
    setChecked(again ? t`Checking` : "");
    if (!allowed || (!connection && (!typed || !canCheck))) return;
    const ctrl = new AbortController();
    const timer = setTimeout(async () => {
      try {
        if (connection) {
          const result = await api.checkDrain(
            connection === saved && id && sourcesJSON === savedSourcesJSON && sameServices && sameSelector
              ? { id }
              : {
                  id: savedList ? id : "",
                  connection,
                  allow: JSON.parse(scopeJSON),
                  sources: JSON.parse(sourcesJSON),
                  scope: project,
                  serverSelector,
                  servers: JSON.parse(checkServersJSON),
                },
            { signal: ctrl.signal },
          );
          if (ctrl.signal.aborted) return;
          if (mixed) {
            const extra = await api.checkDrain(
              { connection, sources: JSON.parse(controlJSON), scope: project },
              { signal: ctrl.signal },
            );
            if (ctrl.signal.aborted) return;
            result.servers.push(...extra.servers);
          }
          setSeries(result.series);
          const states = result.servers;
          detect(states.some((s) => s.code === "private"));
          setChecked(
            states.some((s) => s.code === "private")
              ? t`Reachable. Credentials are checked once an admin approves.`
              : states.some((s) => s.code === "reads")
                ? t`This key can read logs too. A key that can only send is safer.`
                : states.some((s) => s.code === "legacy")
                  ? t`Loki does not keep structured metadata.`
                  : states.length && states.every((s) => s.code === "passed")
                    ? t`Check passed`
                    : t`Check the destination`,
          );
        } else {
          // The check sends what the drain sends: a metric point alone for metrics alone.
          const result = await links.checkConnection(
            { ...fields, server: from, drainSources: JSON.parse(sourcesJSON) },
            { signal: ctrl.signal },
          );
          if (ctrl.signal.aborted) return;
          detect(result.code === "private");
          setChecked(result.passed && !result.code ? t`Check passed` : result.words);
        }
      } catch (err) {
        if (!ctrl.signal.aborted) setChecked(sentence(err));
      }
    }, 600);
    return () => {
      ctrl.abort();
      clearTimeout(timer);
    };
  }, [
    api,
    links,
    allowed,
    connection,
    id,
    saved,
    canCheck,
    fields,
    from,
    scopeJSON,
    sourcesJSON,
    controlJSON,
    mixed,
    sameServices,
    savedSourcesJSON,
    project,
    typed,
    t,
    again,
    serverSelector,
    sameSelector,
    savedList,
    checkServersJSON,
  ]);
  const save = () =>
    sheet.open({
      kind: "propose",
      summary: t`Add the connection ${newName}`,
      edits: [
        {
          resource: { kind: "connection", name: newName },
          spec: {
            kind: {
              case: "connection",
              value: {
                ...fields,
                kind: linkKinds[form],
                reach: project === org ? ConnectionReach.EVERY : ConnectionReach.PROJECTS,
                projects: project === org ? [] : [project],
              },
            },
          },
        },
      ],
      onClose: (change) => {
        if (change?.state === ChangeState.APPLIED) {
          setPassword("");
          void listed.refetch();
          choose(newName);
        }
      },
    });
  const plan = (action: "remove" | "save" | "pause" | "resume") => {
    const value = {
      connection,
      sources,
      minLevel: level,
      pace: Number(pace),
      paused: editing?.spec?.paused ?? false,
      allow,
      privateDestination,
      serverSelector: onServers ? serverSelector : "",
      servers: onServers ? servers : [],
      queryStrings: access && queryStrings,
      clientAddresses: access ? clientAddresses : "",
    };
    const events = {
      ...value,
      sources: control,
      allow: [],
      servers: [],
      serverSelector: "",
      queryStrings: false,
      clientAddresses: "",
      minLevel: history?.spec?.minLevel || "info",
    };
    const primary = peer
      ? controlFirst
        ? events
        : value
      : control.length && (!sources.length || controlFirst)
        ? events
        : value;
    const secondary = {
      ...(controlFirst ? value : events),
      pace: peer?.spec?.pace ?? value.pace,
      paused: peer?.spec?.paused ?? value.paused,
      privateDestination: peer?.spec?.privateDestination ?? value.privateDestination,
    };
    const suffix = controlFirst ? "-apps" : "-events";
    sheet.open({
      kind: "propose",
      summary: t`Change log drain ${name}`,
      edits: [
        {
          resource: { kind: "drain", scope: project, name },
          baseRevision: editing?.revision ?? 0n,
          ...(action === "remove" || (action === "save" && !primary.sources.length)
            ? { delete: true }
            : {
                spec: {
                  kind: {
                    case: "drain" as const,
                    value:
                      action === "save"
                        ? primary
                        : {
                            connection: saved ?? "",
                            allow: editing?.spec?.allow ?? [],
                            sources: editing?.spec?.sources ?? ["container-logs"],
                            minLevel: editing?.spec?.minLevel ?? "info",
                            pace: editing?.spec?.pace ?? 1048576,
                            privateDestination: editing?.spec?.privateDestination ?? false,
                            serverSelector: editing?.spec?.serverSelector ?? "",
                            servers: editing?.spec?.servers ?? [],
                            queryStrings: editing?.spec?.queryStrings ?? false,
                            clientAddresses: editing?.spec?.clientAddresses ?? "",
                            paused: action === "pause",
                          },
                  },
                },
              }),
        },
        ...(action === "save" && (mixed || peer)
          ? [
              {
                resource: {
                  kind: "drain",
                  scope: project,
                  name: peer?.name ?? splitName(name, suffix),
                },
                baseRevision: peer?.revision ?? 0n,
                ...(secondary.sources.length
                  ? { spec: { kind: { case: "drain" as const, value: secondary } } }
                  : { delete: true }),
              },
            ]
          : []),
      ],
      onClose: (change) => {
        if (change) onClose();
      },
    });
  };
  return (
    <Sheet
      open
      title={editing ? name : t`Add drain`}
      onClose={onClose}
      footer={
        <>
          {editing ? (
            <Button variant="ghost" onClick={() => plan("remove")}>
              <Trans>Remove</Trans>
            </Button>
          ) : null}
          <Button variant="secondary" onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          {connection ? (
            <Button
              variant="primary"
              onClick={() => plan("save")}
              disabled={
                !name ||
                !project ||
                (sources.length > 0 && !(allow.length || onServers)) ||
                !(sources.length || control.length) ||
                !Number.isInteger(pace) ||
                pace <= 0 ||
                pace > 16 << 20
              }
            >
              <Trans>Review plan</Trans>
            </Button>
          ) : (
            <Button variant="primary" onClick={save} disabled={!typed || !newName || !project} {...install.off}>
              <Trans>Review connection</Trans>
            </Button>
          )}
        </>
      }
    >
      <div className="connection-sheet">
        {editing ? (
          <div className="integrations-head">
            <Health row={editing} />
            <Button size="sm" onClick={() => plan(editing.spec?.paused ? "resume" : "pause")}>
              {editing.spec?.paused ? t`Resume` : t`Pause`}
            </Button>
          </div>
        ) : (
          <TextField label={t`Name`} value={name} onChange={(e) => setName(e.target.value)} />
        )}
        <SelectField
          label={t`Project`}
          value={project}
          disabled={!!editing}
          onChange={(e) => {
            pick(e.target.value);
            select(undefined);
          }}
          options={[
            // Server metrics need a drain for every project, even with one.
            ...(install.allowed && org ? [{ value: org, label: t`Every project` }] : []),
            ...projects.map((p) => ({ value: p.id, label: p.displayName || p.resource?.name || p.id })),
          ]}
        />
        <SelectField
          label={t`Connection`}
          value={connection}
          onChange={(e) => {
            choose(e.target.value);
            setOverride(false);
            detect(false);
          }}
          options={[
            { value: "", label: t`New connection` },
            ...destinations.map((c) => ({ value: c.name, label: c.displayName || c.name })),
          ]}
        />
        {!connection ? (
          <>
            <TextField label={t`Connection name`} value={newName} onChange={(e) => setNewName(e.target.value)} />
            <SelectField
              label={t`Provider`}
              value={template}
              options={templates.map((v) => ({ value: v.id, label: v.label }))}
              onChange={(e) => {
                const item = templates.find((v) => v.id === e.target.value);
                if (item) {
                  setOverride(false);
                  detect(false);
                  setTemplate(item.id);
                  setURL(item.url ?? "");
                  setHeader(item.header ?? "");
                  setHost(item.host ?? "");
                  setPort(item.port ?? 6514);
                  setPassword("");
                  setUser("");
                  setSecret("");
                  setMetricChoice(undefined);
                }
              }}
            />
            {form === "datadog" ? (
              <SelectField
                label={t`Site`}
                value={site}
                options={datadogSites}
                onChange={(e) => {
                  setSite(e.target.value);
                  setPassword("");
                }}
              />
            ) : form === "syslog" ? (
              <>
                <TextField
                  label={t`Host`}
                  value={host}
                  placeholder="logs.example.com"
                  onChange={(e) => {
                    setOverride(false);
                    detect(false);
                    setHost(e.target.value.trim());
                    setPassword("");
                  }}
                />
                <TextField
                  label={t`TLS port`}
                  type="number"
                  value={port ? String(port) : ""}
                  onChange={(e) => {
                    setPort(Number(e.target.value));
                    setPassword("");
                  }}
                />
              </>
            ) : (
              <TextField
                label={form === "https_json" ? t`URL` : t`Ingest URL`}
                type="url"
                value={url}
                onChange={(e) => {
                  setOverride(false);
                  detect(false);
                  setURL(e.target.value);
                  setPassword("");
                  setSecret("");
                }}
              />
            )}
            {loki ? (
              <>
                <TextField label={t`Tenant`} value={tenant} onChange={(e) => setTenant(e.target.value)} />
                <TextField label={t`User`} value={user} onChange={(e) => setUser(e.target.value)} />
              </>
            ) : form === "otlp" || form === "https_json" ? (
              <TextField label={t`Header name`} value={header} onChange={(e) => setHeader(e.target.value)} />
            ) : null}
            {form !== "syslog" || picked0?.tokenElement ? (
              <TextField
                label={
                  form === "loki"
                    ? t`Password or token`
                    : form === "datadog"
                      ? t`API key`
                      : form === "syslog"
                        ? t`Source token`
                        : t`Header value`
                }
                type="password"
                autoComplete="off"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                hint={t`Paste a key that can only send.`}
              />
            ) : null}
            {form === "https_json" ? (
              <TextField
                label={t`Signing secret`}
                type="password"
                autoComplete="off"
                value={secret}
                onChange={(e) => setSecret(e.target.value)}
                hint={t`Signs each body as webhooks are signed.`}
              />
            ) : null}
            {form === "syslog" ? (
              <Advanced summary={t`Your own CA`}>
                <div className="drain-ca">
                  <label className="dw-label" htmlFor="drain-ca">
                    <Trans>CA certificate (PEM), trusted in place of public roots</Trans>
                  </label>
                  <input
                    type="file"
                    accept=".pem,.crt"
                    aria-label={t`Load CA file`}
                    onChange={(e) => void e.target.files?.[0]?.text().then(setCA)}
                  />
                  <textarea
                    id="drain-ca"
                    rows={4}
                    spellCheck={false}
                    placeholder="-----BEGIN CERTIFICATE-----"
                    value={ca}
                    onChange={(e) => setCA(e.target.value)}
                  />
                </div>
              </Advanced>
            ) : null}
          </>
        ) : null}
        <div aria-live="polite" className="integrations-head">
          <span>
            {detected ? (
              <strong>
                <Trans>Private destination</Trans> ·{" "}
              </strong>
            ) : null}
            {checked}
          </span>
          <Button variant="secondary" size="sm" onClick={() => retry((n) => n + 1)} disabled={!allowed}>
            <Trans>Check</Trans>
          </Button>
        </div>
        <Switch checked={sendLogs} label={t`App logs`} onChange={setSendLogs} />
        <Switch
          checked={metrics}
          disabled={!takesMetrics}
          label={t`Metrics`}
          description={
            !takesMetrics
              ? kind === LinkKind.SYSLOG
                ? t`Syslog takes logs only.`
                : t`Loki takes logs only.`
              : project === org
                ? t`Apps and the servers they run on`
                : t`CPU, memory and health of each app`
          }
          onChange={(on) => setMetricChoice(on ? metricsOn : [])}
        />
        {metrics && series ? (
          <p className="settings-meta">
            {seriesWords(series)}
            {kind === LinkKind.DATADOG ? ` ${customMetricWords(series.total)}` : null}
          </p>
        ) : null}
        {kind === LinkKind.DATADOG && !askedFor ? (
          <p className="settings-meta">
            <Trans>Container metrics are off: Datadog bills each series.</Trans>
          </p>
        ) : null}
        {kind === LinkKind.SYSLOG ? (
          <p className="settings-meta">
            <Trans>Syslog has no receipt. Lines in flight when the connection drops can be lost.</Trans>
          </p>
        ) : null}
        {forEvery ? (
          <>
            <Switch
              checked={activity}
              label={t`Activity`}
              description={t`Events from the control server`}
              onChange={setActivity}
            />
            <Switch
              checked={audit}
              disabled={!owner}
              label={t`Audit log`}
              description={
                <>
                  <span>
                    <Trans>Sign-ins and all other audited actions</Trans>
                  </span>
                  {!owner ? (
                    <span>
                      {" "}
                      <Trans>Only the owner can apply this with a passkey</Trans>
                    </span>
                  ) : null}
                </>
              }
              onChange={setAudit}
            />
            {mixed ? (
              <span className="settings-meta">
                <Trans>Two drains share this connection, one for the control server and one for the agents.</Trans>
              </span>
            ) : null}
            {serverSources.map((src) => (
              <Switch
                key={src}
                checked={ownSources.includes(src)}
                label={ownWords[src].label}
                description={ownWords[src].hint}
                onChange={(on) => setOwnSources(on ? [...ownSources, src] : ownSources.filter((v) => v !== src))}
              />
            ))}
            {onServers ? (
              <SelectField
                label={t`Servers`}
                value={selector}
                onChange={(e) => setSelector(e.target.value)}
                options={[
                  ...(savedServers.length && !editing?.spec?.serverSelector
                    ? [
                        {
                          value: "saved",
                          label:
                            savedServers.length <= 2
                              ? savedServers.map((s) => s.name || s.server).join(", ")
                              : plural(savedServers.length, {
                                  one: "The # server it reads",
                                  other: "The # servers it reads",
                                }),
                        },
                      ]
                    : []),
                  {
                    value: "*",
                    label: plural(fleet.length, { one: "Every server · # server", other: "Every server · # servers" }),
                  },
                  ...selectors.map((sel) => ({
                    value: sel,
                    label: `${sel} · ${plural(matching(sel), { one: "# server", other: "# servers" })}`,
                  })),
                ]}
              />
            ) : null}
          </>
        ) : null}
        {(apps ? offered : []).map((s) => (
          <Switch
            key={s.id}
            checked={ids.includes(s.id)}
            label={[resources.find((r) => r.id === s.resource?.scope)?.resource?.name, s.resource?.name].join(" / ")}
            onChange={(on) => select(on ? [...ids, s.id] : ids.filter((v) => v !== s.id))}
          />
        ))}
        {sends(sources).logs && sources.length ? (
          <SelectField
            label={t`Minimum level`}
            value={level}
            onChange={(e) => setLevel(e.target.value)}
            options={["trace", "debug", "info", "warn", "error", "fatal"].map((value) => ({ value, label: value }))}
          />
        ) : null}
        <Advanced summary={t`More`}>
          <div className="connection-sheet">
            <SelectField
              label={t`Pace per server`}
              value={custom ? "custom" : String(pace)}
              options={[
                ...presets.map((n) => ({ value: String(n), label: formatDrainPace(n, i18n.locale) })),
                { value: "custom", label: t`Custom` },
              ]}
              onChange={(e) => {
                setCustom(e.target.value === "custom");
                if (e.target.value !== "custom") setPace(Number(e.target.value));
              }}
            />
            {custom ? (
              <TextField
                label={t`Custom pace (KiB/s)`}
                type="number"
                value={pace ? String(pace / 1024) : ""}
                onChange={(e) => setPace(Number(e.target.value) * 1024)}
              />
            ) : null}
            {access ? (
              <>
                <SelectField
                  label={t`Client addresses`}
                  value={clientAddresses}
                  onChange={(e) => setClientAddresses(e.target.value)}
                  options={[
                    { value: "masked", label: t`Masked to /24 and /48` },
                    { value: "full", label: t`Full` },
                  ]}
                />
                <Switch
                  checked={queryStrings}
                  label={t`Query strings`}
                  description={t`Setup keys and sign-in codes are always left out`}
                  onChange={setQueryStrings}
                />
              </>
            ) : null}
          </div>
        </Advanced>
        {!detected ? (
          <Advanced summary={t`Private destination`}>
            <Switch checked={override} label={t`Request approval for a private destination`} onChange={setOverride} />
          </Advanced>
        ) : null}
        {sendLogs ? (
          <p className="settings-meta">
            <Trans>Values Dockwell knows are secret are masked. Anything else an app prints is sent as printed.</Trans>
          </p>
        ) : null}
      </div>
    </Sheet>
  );
}
