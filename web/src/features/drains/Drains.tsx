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
import { useChangeSheet } from "../changes/ChangeSheet";
import { useConnections } from "../connections/useConnections";
import { useAllResources } from "../projects/useProjects";
import { useSharedFleetView } from "../servers/useFleet";
import "../connections/Connections.css";
import { seriesWords } from "./series";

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
  if (s.code !== "sending" && s.code !== "api") return s.code;
  if (s.growing || s.behindBytes > 0n) return "behind";
  // Metrics have states of their own beside the logs' (ADR 0141 slice 2).
  const metrics = s.metrics?.code;
  if (metrics && metrics !== "sending") return metrics;
  if (s.clockSkewSeconds !== 0n) return "skew";
  return "sending";
}

function tone(code: string) {
  if (code === "sending") return "healthy";
  if (
    ["behind", "waiting", "paused", "expired", "held", "empty", "no_cgroup", "lost", "skew", "rejected"].includes(code)
  )
    return "degraded";
  return "down";
}

/** What a drain sends: logs, metrics, or both. */
function sends(sources: readonly string[] | undefined) {
  const list = sources?.length ? sources : ["container-logs"];
  return { logs: list.includes("container-logs"), metrics: list.some((s) => s.endsWith("-metrics")) };
}

function Health({ row, server, manage }: { row: DrainInfo; server?: string; manage?: () => void }) {
  const { t } = useLingui();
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
        return t`Some lines were lost to rotation`;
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
      {problem && (code === "skew" || code === "no_cgroup") ? (
        <RouterButtonLink to="/servers/$serverId" params={{ serverId: problem.server }} size="sm">
          <Trans>Show server</Trans>
        </RouterButtonLink>
      ) : null}
      {problem && code === "checkpoint" ? (
        <RouterButtonLink to="/servers/$serverId" params={{ serverId: problem.server }} size="sm">
          <Trans>Check storage</Trans>
        </RouterButtonLink>
      ) : null}
      {manage ? (
        <Button size="sm" variant="secondary" onClick={manage}>
          <Trans>Manage</Trans>
        </Button>
      ) : null}
    </div>
  );
}

function ChangeKey({ name, onClose }: { name: string; onClose: () => void }) {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const list = useConnections();
  const saved = list.data?.connections.find((c) => c.name === name);
  const [password, setPassword] = useState("");
  const [header, setHeader] = useState("");
  const loki = saved?.kind === LinkKind.LOKI;
  const review = () => {
    if (!saved?.revision || !saved.endpoint) return;
    sheet.open({
      kind: "propose",
      summary: t`Change the connection ${name}`,
      edits: [
        {
          resource: { kind: "connection", name },
          baseRevision: saved.revision,
          spec: {
            kind: {
              case: "connection",
              value: loki ? { loki: { password } } : { otlp: { headers: [{ name: header, value: password }] } },
            },
          },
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
          <Button variant="primary" onClick={review} disabled={!password || !saved?.revision || !saved.endpoint}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <div className="connection-sheet">
        <strong>{name}</strong>
        <span className="settings-meta">{saved?.endpoint}</span>
        {saved && !loki ? (
          <TextField
            label={t`Header name`}
            hint={t`Required when the connection has more than one header.`}
            value={header}
            onChange={(e) => setHeader(e.target.value)}
          />
        ) : null}
        <TextField
          type="password"
          autoComplete="off"
          label={loki ? t`Password or token` : t`Header value`}
          value={password}
          onChange={(e) => setPassword(e.target.value)}
        />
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
            const meta = [
              row.kind,
              row.host,
              sends(row.spec?.sources).logs ? t`Logs` : "",
              sends(row.spec?.sources).metrics ? t`Metrics` : "",
              [...new Set(row.spec?.allow.map((a) => a.projectName))].join(", "),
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
                  {!row.held && !row.spec?.paused && row.servers.some((s) => s.code === "api") ? (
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
const templates = [
  { id: "loki", label: "Loki", url: "", header: "" },
  { id: "grafana", label: "Grafana Cloud · Loki", url: "", header: "" },
  { id: "otlp", label: "OTLP · HTTP", url: "", header: "Authorization" },
  { id: "otlp-grpc", label: "OTLP · gRPC", url: "", header: "Authorization" },
  { id: "grafana-otlp", label: "Grafana Cloud · OTLP", url: "", header: "Authorization" },
  { id: "honeycomb", label: "Honeycomb", url: "https://api.honeycomb.io/v1/logs", header: "x-honeycomb-team" },
  { id: "newrelic", label: "New Relic", url: "https://otlp.nr-data.net/v1/logs", header: "api-key" },
  { id: "axiom", label: "Axiom", url: "https://api.axiom.co/v1/logs", header: "Authorization" },
];
function DrainSheet({
  app,
  editing,
  onClose,
}: {
  app: string | undefined;
  editing: DrainInfo | undefined;
  onClose: () => void;
}) {
  const { t, i18n } = useLingui();
  const may = useMay();
  const sheet = useChangeSheet();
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
  const [selected, select] = useState<string[] | undefined>(editing?.spec?.allow.map((a) => a.service));
  const offered = services.filter((s) => s.id && (project === org || projectOf(s.resource?.scope) === project));
  const ids = selected ?? offered.map((s) => s.id);
  const allow = offered
    .filter((s) => ids.includes(s.id))
    .map((s) => ({ service: s.id, environment: s.resource?.scope ?? "" }));
  const listed = useConnections();
  const destinations = (listed.data?.connections ?? []).filter(
    (c) => c.kind === LinkKind.LOKI || c.kind === LinkKind.OTLP,
  );
  const [name, setName] = useState(editing?.name ?? "app-logs");
  const [connection, choose] = useState(editing?.spec?.connection ?? "");
  const [newName, setNewName] = useState("log-store");
  const [template, setTemplate] = useState("loki");
  const [url, setURL] = useState("");
  const [tenant, setTenant] = useState("");
  const [user, setUser] = useState("");
  const [password, setPassword] = useState("");
  const [header, setHeader] = useState("");
  const [level, setLevel] = useState(editing?.spec?.minLevel ?? "info");
  const saved0 = editing?.spec?.sources ?? [];
  const [sendLogs, setSendLogs] = useState(!editing || !saved0.length || saved0.includes("container-logs"));
  // The metric sources picked here; until the switch is touched, what's saved
  // stays as it is, so an edit of pace never sends more than before.
  const [metricChoice, setMetricChoice] = useState<string[]>();
  const [series, setSeries] = useState<DrainSeries>();
  const [pace, setPace] = useState(editing?.spec?.pace ?? 1048576);
  const [custom, setCustom] = useState(!presets.includes(pace));
  const [detected, detect] = useState(false);
  const [override, setOverride] = useState(editing?.spec?.privateDestination ?? false);
  const privateDestination = detected || override;
  const [checked, setChecked] = useState("");
  const [again, retry] = useState(0);
  const loki = template === "loki" || template === "grafana";
  // Metrics go to OTLP alone, and are on by default there.
  const chosen = connection ? destinations.find((c) => c.name === connection) : undefined;
  const takesMetrics = connection ? chosen?.kind === LinkKind.OTLP : !loki;
  const metricDefaults = project === org ? ["container-metrics", "host-metrics"] : ["container-metrics"];
  const metricSources = takesMetrics
    ? (metricChoice ?? (editing ? saved0.filter((s) => s.endsWith("-metrics")) : metricDefaults)).filter(
        (s) => s !== "host-metrics" || project === org,
      )
    : [];
  const metrics = metricSources.length > 0;
  const sources = [...(sendLogs ? ["container-logs"] : []), ...metricSources];
  const sourcesJSON = JSON.stringify(sources);
  const savedSourcesJSON = JSON.stringify(saved0);
  // A saved drain is checked as saved only while its services are; a change
  // of them is checked as the form, so the estimate follows it.
  const sameServices =
    JSON.stringify(allow.map((a) => a.service).sort()) ===
    JSON.stringify((editing?.spec?.allow ?? []).map((a) => a.service).sort());
  const fields = useMemo(
    () =>
      loki
        ? { loki: { url, user, password, tenant } }
        : {
            otlp: {
              url,
              headers: password ? [{ name: header, value: password }] : [],
              protocol: template === "otlp-grpc" ? "grpc" : "",
            },
          },
    [loki, url, user, password, tenant, header, template],
  );
  const allowed = may(DrainService.method.checkDrain).allowed;
  const from = offered.flatMap((s) => (ids.includes(s.id) ? s.deployments.map((d) => d.serverId) : []))[0] ?? "";
  const scopeJSON = JSON.stringify(allow);
  const id = editing?.id;
  const saved = editing?.spec?.connection;
  const canCheck = may(ConnectionService.method.checkConnection).allowed;
  useEffect(() => {
    detect(false);
    setSeries(undefined);
    setChecked(again ? t`Checking` : "");
    if (!allowed || (!connection && (!url.startsWith("https://") || !canCheck))) return;
    const ctrl = new AbortController();
    const timer = setTimeout(async () => {
      try {
        if (connection) {
          const result = await api.checkDrain(
            connection === saved && id && sourcesJSON === savedSourcesJSON && sameServices
              ? { id }
              : { connection, allow: JSON.parse(scopeJSON), sources: JSON.parse(sourcesJSON), scope: project },
            { signal: ctrl.signal },
          );
          if (ctrl.signal.aborted) return;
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
          const result = await links.checkConnection({ ...fields, server: from }, { signal: ctrl.signal });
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
    sameServices,
    savedSourcesJSON,
    project,
    url,
    t,
    again,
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
                kind: loki ? LinkKind.LOKI : LinkKind.OTLP,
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
    };
    sheet.open({
      kind: "propose",
      summary: t`Change log drain ${name}`,
      edits: [
        {
          resource: { kind: "drain", scope: project, name },
          baseRevision: editing?.revision ?? 0n,
          ...(action === "remove"
            ? { delete: true }
            : {
                spec: {
                  kind: {
                    case: "drain" as const,
                    value:
                      action === "save"
                        ? value
                        : {
                            connection: saved ?? "",
                            allow: editing?.spec?.allow ?? [],
                            sources: editing?.spec?.sources ?? ["container-logs"],
                            minLevel: editing?.spec?.minLevel ?? "info",
                            pace: editing?.spec?.pace ?? 1048576,
                            privateDestination: editing?.spec?.privateDestination ?? false,
                            paused: action === "pause",
                          },
                  },
                },
              }),
        },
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
                !allow.length ||
                !sources.length ||
                !Number.isInteger(pace) ||
                pace <= 0 ||
                pace > 16 << 20
              }
            >
              <Trans>Review plan</Trans>
            </Button>
          ) : (
            <Button variant="primary" onClick={save} disabled={!url || !newName || !project} {...install.off}>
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
                  setURL(item.url);
                  setHeader(item.header);
                  setPassword("");
                  setUser("");
                }
              }}
            />
            <TextField
              label={t`Ingest URL`}
              type="url"
              value={url}
              onChange={(e) => {
                setOverride(false);
                detect(false);
                setURL(e.target.value);
                setPassword("");
              }}
            />
            {loki ? (
              <>
                <TextField label={t`Tenant`} value={tenant} onChange={(e) => setTenant(e.target.value)} />
                <TextField label={t`User`} value={user} onChange={(e) => setUser(e.target.value)} />
              </>
            ) : (
              <TextField label={t`Header name`} value={header} onChange={(e) => setHeader(e.target.value)} />
            )}
            <TextField
              label={loki ? t`Password or token` : t`Header value`}
              type="password"
              autoComplete="off"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              hint={t`Paste a key that can only send.`}
            />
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
        <Switch checked={sendLogs} label={t`Logs`} onChange={setSendLogs} />
        <Switch
          checked={metrics}
          disabled={!takesMetrics}
          label={t`Metrics`}
          description={
            !takesMetrics
              ? t`Loki takes logs only.`
              : project === org
                ? t`Apps and the servers they run on`
                : t`CPU, memory and health of each app`
          }
          onChange={(on) => setMetricChoice(on ? metricDefaults : [])}
        />
        {metrics && series ? <p className="settings-meta">{seriesWords(series)}</p> : null}
        {offered.map((s) => (
          <Switch
            key={s.id}
            checked={ids.includes(s.id)}
            label={[resources.find((r) => r.id === s.resource?.scope)?.resource?.name, s.resource?.name].join(" / ")}
            onChange={(on) => select(on ? [...ids, s.id] : ids.filter((v) => v !== s.id))}
          />
        ))}
        <SelectField
          label={t`Minimum level`}
          value={level}
          onChange={(e) => setLevel(e.target.value)}
          options={["trace", "debug", "info", "warn", "error", "fatal"].map((value) => ({ value, label: value }))}
        />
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
        {!detected ? (
          <Advanced summary={t`Private destination`}>
            <Switch checked={override} label={t`Request approval for a private destination`} onChange={setOverride} />
          </Advanced>
        ) : null}
        <p className="settings-meta">
          <Trans>Values Dockwell knows are secret are masked. Anything else an app prints is sent as printed.</Trans>
        </p>
      </div>
    </Sheet>
  );
}
