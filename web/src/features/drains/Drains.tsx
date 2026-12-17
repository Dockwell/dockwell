// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  ChangeState,
  ConnectionReach,
  ConnectionService,
  type DrainInfo,
  DrainService,
  LinkKind,
} from "@dockwell/api";
import { Advanced, Button, SelectField, Sheet, StatusBadge, Switch, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useMemo, useState } from "react";
import { sentence } from "../../lib/errors";
import { useServices } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useConnections } from "../connections/useConnections";
import { useAllResources } from "../projects/useProjects";
import "../connections/Connections.css";

function useDrainList() {
  const may = useMay();
  const allowed = may(DrainService.method.listDrains).allowed;
  const query = useQuery(DrainService.method.listDrains, {}, { enabled: allowed, refetchInterval: 30000 });
  return { allowed, rows: query.data?.drains ?? [], refresh: query.refetch };
}
function Health({ row, server }: { row: DrainInfo; server?: string }) {
  const { t } = useLingui();
  const statuses = row.servers.filter((s) => !server || s.server === server);
  const problem = statuses.find((s) => s.code !== "sending" || s.growing);
  const state = row.held
    ? t`Review changes`
    : row.spec?.paused
      ? t`Paused`
      : !statuses.length
        ? t`No services on a server`
        : !problem
          ? t`Sending`
          : problem.code === "key"
            ? t`Key refused. Change the key.`
            : problem.code === "mask" || problem.code === "unbound" || problem.code === "ambiguous"
              ? t`Redeploy to send these logs`
              : problem.code === "waiting"
                ? t`Waiting for the server`
                : problem.code === "api"
                  ? t`Sending without a delivery guarantee`
                  : problem.code === "checkpoint"
                    ? t`Lost position. Check server storage.`
                    : problem.code === "expired"
                      ? t`Reconnect the server`
                      : problem.code === "gap"
                        ? t`Some lines were lost to rotation`
                        : problem.behindBytes > 0n
                          ? t`Behind by ${problem.behindSeconds} seconds`
                          : t`Check the destination`;
  return (
    <StatusBadge
      status={row.held || problem ? "unknown" : row.spec?.paused || !statuses.length ? "unknown" : "healthy"}
      label={state}
      labelIsState
    />
  );
}

export function ServerDrains({ server }: { server: string }) {
  const { rows } = useDrainList();
  const here = rows.filter((d) => d.servers.some((s) => s.server === server));
  const worst =
    here.find((d) => d.held || d.servers.some((s) => s.server === server && (s.code !== "sending" || s.growing))) ??
    here[0];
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
                <Trans>Drains</Trans>
              </Button>
            ) : (
              add
            )
          ) : null}
        </div>
      ) : allowed ? (
        <section data-cards="1" className="integrations-section" aria-label={t`Log and metric drains`}>
          <div className="integrations-head">
            <h2 className="dw-text-heading">
              <Trans>Log and metric drains</Trans>
            </h2>
            {add}
          </div>
          {matching.map((row) => (
            <div className="integrations-head drain-row" key={row.id}>
              <strong>{row.name}</strong>
              <span className="settings-meta">
                {row.kind} · {row.host} · <Trans>Container logs</Trans> ·{" "}
                {[...new Set(row.spec?.allow.map((a) => a.projectName))].join(", ")}
              </span>
              <Health row={row} />
              <Button size="sm" variant="secondary" onClick={() => setOpen({ editing: row })}>
                <Trans>Manage</Trans>
              </Button>
            </div>
          ))}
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

const templates = [
  { id: "loki", label: "Loki", url: "", header: "" },
  { id: "grafana", label: "Grafana Cloud · Loki", url: "", header: "" },
  { id: "otlp", label: "OTLP · HTTP", url: "", header: "Authorization" },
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
  const { t } = useLingui();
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
  const [pace, setPace] = useState(String(editing?.spec?.pace ?? 1048576));
  const [privateDestination, setPrivate] = useState(editing?.spec?.privateDestination ?? false);
  const [checked, setChecked] = useState("");
  const [again, retry] = useState(0);
  const loki = template === "loki" || template === "grafana";
  const fields = useMemo(
    () =>
      loki
        ? { loki: { url, user, password, tenant } }
        : { otlp: { url, headers: password ? [{ name: header, value: password }] : [] } },
    [loki, url, user, password, tenant, header],
  );
  const allowed = may(DrainService.method.checkDrain).allowed;
  const from = offered.flatMap((s) => (ids.includes(s.id) ? s.deployments.map((d) => d.serverId) : []))[0] ?? "";
  const scopeJSON = JSON.stringify(allow);
  const id = editing?.id;
  const saved = editing?.spec?.connection;
  const canCheck = may(ConnectionService.method.checkConnection).allowed;
  useEffect(() => {
    setChecked(again ? t`Checking` : "");
    if (!allowed || (!connection && (!url.startsWith("https://") || !canCheck))) return;
    const ctrl = new AbortController();
    const timer = setTimeout(async () => {
      try {
        if (connection) {
          const result = await api.checkDrain(
            connection === saved && id ? { id } : { connection, allow: JSON.parse(scopeJSON) },
            { signal: ctrl.signal },
          );
          const states = result.servers;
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
  }, [api, links, allowed, connection, id, saved, canCheck, fields, from, scopeJSON, url, t, again]);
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
      sources: ["container-logs"],
      minLevel: level,
      pace: Number(pace),
      paused: editing?.spec?.paused ?? false,
      allow,
      privateDestination,
    };
    sheet.open({
      kind: "propose",
      summary: t`Change log forwarding for ${name}`,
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
                            sources: ["container-logs"],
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
              disabled={!name || !project || !allow.length || !Number(pace)}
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
            ...(install.allowed && projects.length > 1 ? [{ value: org, label: t`Every project` }] : []),
            ...projects.map((p) => ({ value: p.id, label: p.displayName || p.resource?.name || p.id })),
          ]}
        />
        <SelectField
          label={t`Connection`}
          value={connection}
          onChange={(e) => choose(e.target.value)}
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
          <span>{checked}</span>
          <Button variant="secondary" size="sm" onClick={() => retry((n) => n + 1)} disabled={!allowed}>
            <Trans>Check</Trans>
          </Button>
        </div>
        <Switch checked disabled label={t`Container logs`} onChange={() => {}} />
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
        <Advanced summary={t`Pace and private destinations`}>
          <TextField
            label={t`Bytes per second on each server`}
            type="number"
            value={pace}
            onChange={(e) => setPace(e.target.value)}
          />
          <Switch
            checked={privateDestination}
            label={t`Request approval for a private destination`}
            onChange={setPrivate}
          />
        </Advanced>
        <p className="settings-meta">
          <Trans>Values Dockwell knows are secret are masked. Anything else an app prints is sent as printed.</Trans>
        </p>
      </div>
    </Sheet>
  );
}
