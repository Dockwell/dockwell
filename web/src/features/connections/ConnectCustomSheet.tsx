// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  ChangeState,
  ConnectionCustomType,
  type ConnectionInfo,
  ConnectionService,
  LinkKind,
  type ServiceInfo,
} from "@dockwell/api";
import { Button, Callout, Loading, SelectField, Sheet, SkeletonField, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useId, useMemo, useRef, useState } from "react";

import { sentence } from "../../lib/errors";
import { appOf, environmentOf, nameOf } from "../apps/app";
import { usePlaces } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useConnectableApps } from "./ConnectStorageSheet";
import { CustomConnectionSheet, useCustomTypeLabels } from "./CustomConnectionSheet";
import {
  boundedTemplateFields,
  CustomTemplates,
  customEnvName,
  type Template,
  templatesFrom,
  templateValues,
  validTemplates,
} from "./CustomTemplates";
import { useConnections } from "./useConnections";

export function ConnectCustomSheet({
  service: fixedService,
  connection: fixedConnection,
  onClose,
}: {
  service?: ServiceInfo;
  connection?: ConnectionInfo;
  onClose: () => void;
}) {
  const { t } = useLingui();
  const form = useId();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const client = useMemo(() => createClient(ConnectionService, transport), [transport]);
  const types = useCustomTypeLabels();
  const may = useMay();
  const mayCreate = may(ConnectionService.method.createCustomConnection).allowed;
  const [creating, setCreating] = useState(false);
  const mayUpload = may(ChangeService.method.proposeChange, { install: true }).allowed;
  const [upload, setUpload] = useState<{ name: string; file: File }>();
  const filePicker = useRef<HTMLInputElement>(null);
  const picking = useRef("");
  const places = usePlaces();
  const apps = useConnectableApps(fixedConnection).filter(
    (a) => !fixedConnection?.uses.some((u) => u.appIds.includes(a.id)),
  );
  const [pickedApp, setPickedApp] = useState("");
  const service = fixedService ?? apps.find((a) => a.id === pickedApp) ?? apps[0];
  const environment = service ? environmentOf(service) : "";
  const project = places.environments.find((e) => e.id === environment)?.scope ?? "";
  const query = useConnections(environment);
  const all = useConnections();
  const candidates = (query.data?.connections ?? []).filter(
    (c) =>
      c.kind === LinkKind.CUSTOM &&
      (c.shared || (!c.custom?.inUse && c.uses.length === 0)) &&
      !c.uses.some((u) => u.appIds.includes(service?.id ?? "")),
  );
  const [picked, setPicked] = useState("");
  const refreshed = fixedConnection ? all.data?.connections.find((c) => c.name === fixedConnection.name) : undefined;
  const connection = refreshed ?? fixedConnection ?? candidates.find((c) => c.name === picked) ?? candidates[0];
  const [aliases, setAliases] = useState<Record<string, string>>({});
  const [paths, setPaths] = useState<Record<string, { path?: string; environmentName?: string }>>({});
  const [editedTemplates, setEditedTemplates] = useState<Template[]>();
  const fields = connection?.custom?.fields ?? [];
  const savedTemplates = templatesFrom(connection?.custom?.templates, connection?.custom?.urlPartTemplates);
  const templates = editedTemplates ?? savedTemplates;
  const bounded = boundedTemplateFields(savedTemplates);
  const mappings = fields
    .filter((f) => f.type !== ConnectionCustomType.FILE)
    .map((f) => ({ field: f, alias: aliases[f.name] ?? f.defaultEnv }));
  const files = fields
    .filter((f) => f.type === ConnectionCustomType.FILE)
    .map((field) => ({
      field,
      path: paths[field.name]?.path ?? `/run/secrets/${connection?.name}/${field.name}`,
      environmentName: paths[field.name]?.environmentName ?? "",
    }));
  const app = service ? appOf(service) : undefined;
  const occupied = new Set([
    ...Object.keys(service?.spec?.variables ?? {}),
    ...Object.keys(service?.spec?.secrets ?? {}),
    ...Object.keys(app?.env ?? {}),
    ...(app?.mounts ?? []).flatMap((mount) =>
      mount.source.case === "secretFile" ? [mount.source.value.environmentName] : [],
    ),
    ...(service?.spec?.runtime ? ["PORT"] : []),
  ]);
  function pathClashes(path: string) {
    return (
      files.filter((f) => f.path === path).length > 1 ||
      files.some((f) => f.path !== path && (f.path.startsWith(`${path}/`) || path.startsWith(`${f.path}/`))) ||
      (app?.mounts ?? []).some(
        (mount) =>
          mount.target === path ||
          mount.target.startsWith(`${path}/`) ||
          ((mount.source.case === "file" || mount.source.case === "secretFile") && path.startsWith(`${mount.target}/`)),
      ) ||
      (app?.tmpfs ?? []).some((mount) => mount.target === path || mount.target.startsWith(`${path}/`))
    );
  }
  const names = [
    ...mappings.map((m) => m.alias),
    ...files.flatMap((f) => (f.environmentName ? [f.environmentName] : [])),
    ...templates.map((row) => row.alias),
  ];
  function nameError(name: string) {
    if (!customEnvName.test(name)) return t`Enter an environment name such as APP_KEY.`;
    if (occupied.has(name) || names.filter((n) => n === name).length > 1)
      return t`This name is in use. Choose another.`;
    return undefined;
  }
  const canReview =
    service &&
    project &&
    connection &&
    fields.length > 0 &&
    names.every((name) => !nameError(name)) &&
    files.every((f) => f.field.set && validFilePath(f.path) && !pathClashes(f.path)) &&
    validTemplates(templates, fields, bounded);

  function resetMapping() {
    setAliases({});
    setPaths({});
    setEditedTemplates(undefined);
  }

  function review() {
    if (!canReview || !service || !connection) return;
    sheet.open({
      kind: "plan",
      make: () =>
        client.connectCustom({
          project,
          environment,
          app: nameOf(service),
          connection: connection.name,
          fields: Object.fromEntries(mappings.map((m) => [m.field.name, m.alias])),
          files: Object.fromEntries(
            files.map(({ field, path, environmentName }) => [field.name, { path, environmentName }]),
          ),
          ...(editedTemplates ? { templates: templateValues(editedTemplates) } : {}),
        }),
      onClose: (change) => {
        if (change?.state !== ChangeState.APPLIED && change?.state !== ChangeState.APPLYING) return;
        void Promise.all([query.refetch(), all.refetch()]).then(onClose);
      },
    });
  }

  if (upload && connection) {
    return (
      <CustomConnectionSheet
        editing={connection}
        existing={all.data?.connections ?? []}
        upload={upload}
        onClose={() => setUpload(undefined)}
        onSaved={() => void query.refetch()}
      />
    );
  }

  if (creating) {
    return (
      <CustomConnectionSheet
        existing={all.data?.connections ?? []}
        project={project}
        onClose={() => setCreating(false)}
        onSaved={(name) => {
          setPicked(name);
          resetMapping();
          void query.refetch();
        }}
      />
    );
  }

  return (
    <Sheet
      open
      title={t`Add from a connection`}
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button type="submit" form={form} disabled={!canReview}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <form
        id={form}
        className="connection-sheet"
        onSubmit={(event) => {
          event.preventDefault();
          review();
        }}
      >
        {fixedService ? null : (
          <SelectField
            label={t`App`}
            value={service?.id ?? ""}
            options={apps.map((a) => ({
              value: a.id,
              label: `${nameOf(a)} · ${places.label(environmentOf(a))}`,
            }))}
            onChange={(e) => {
              setPickedApp(e.target.value);
              resetMapping();
            }}
          />
        )}
        {fixedConnection ? (
          <p className="connections-mono">{fixedConnection.displayName || fixedConnection.name}</p>
        ) : query.isPending ? (
          <Loading label={t`Loading connections`}>
            <SkeletonField />
          </Loading>
        ) : query.error ? (
          <Callout title={t`Dockwell can't read its connections`} tone="critical">
            {sentence(query.error)}
          </Callout>
        ) : candidates.length === 0 ? (
          <Callout
            title={t`No Custom connections available`}
            actions={
              mayCreate && project ? (
                <Button type="button" variant="secondary" size="sm" icon="plus" onClick={() => setCreating(true)}>
                  <Trans>Add a Custom connection</Trans>
                </Button>
              ) : undefined
            }
          >
            {mayCreate ? null : <Trans>An admin adds the connections your apps may use.</Trans>}
          </Callout>
        ) : (
          <SelectField
            label={t({ message: "Connection", context: "choose a saved connection" })}
            value={connection?.name ?? ""}
            options={candidates.map((c) => ({
              value: c.name,
              label: c.displayName || c.name,
            }))}
            onChange={(e) => {
              setPicked(e.target.value);
              resetMapping();
            }}
          />
        )}
        {mappings.length > 0 ? (
          <fieldset className="custom-connection-fields">
            <legend>
              <Trans>Environment variables</Trans>
            </legend>
            {mappings.map(({ field, alias }) => (
              <TextField
                key={field.name}
                label={field.name}
                mono
                value={alias}
                hint={types[field.type]}
                error={nameError(alias)}
                onChange={(e) => setAliases((was) => ({ ...was, [field.name]: e.target.value }))}
              />
            ))}
          </fieldset>
        ) : null}
        {files.length > 0 ? (
          <fieldset className="custom-connection-fields">
            <legend>
              <Trans>Secret files</Trans>
            </legend>
            {files.map(({ field, path, environmentName }) => (
              <div className="custom-connection-field" key={field.name}>
                <TextField
                  label={t`${field.name} mount path`}
                  mono
                  value={path}
                  hint={t`Mounted read-only.`}
                  error={
                    !validFilePath(path)
                      ? t`Enter an absolute path such as /run/secrets/key.`
                      : pathClashes(path)
                        ? t`This path overlaps another mount. Choose a separate path.`
                        : undefined
                  }
                  onChange={(e) =>
                    setPaths((was) => ({ ...was, [field.name]: { ...was[field.name], path: e.target.value } }))
                  }
                />
                <TextField
                  label={t`${field.name} path variable`}
                  optional
                  mono
                  value={environmentName}
                  error={environmentName ? nameError(environmentName) : undefined}
                  onChange={(e) =>
                    setPaths((was) => ({
                      ...was,
                      [field.name]: { ...was[field.name], environmentName: e.target.value },
                    }))
                  }
                />
                {!field.set ? (
                  <div className="custom-connection-hint">
                    {mayUpload ? (
                      <>
                        <span>
                          <Trans>No file uploaded</Trans>
                        </span>
                        <Button
                          type="button"
                          variant="secondary"
                          size="sm"
                          aria-label={t`Upload ${field.name}`}
                          onClick={() => {
                            picking.current = field.name;
                            filePicker.current?.click();
                          }}
                        >
                          <Trans>Upload</Trans>
                        </Button>
                      </>
                    ) : (
                      <Trans>No file uploaded. An install admin can upload it.</Trans>
                    )}
                  </div>
                ) : null}
              </div>
            ))}
            {mayUpload ? (
              <input
                hidden
                ref={filePicker}
                aria-label={t`Upload a secret file`}
                type="file"
                onChange={(e) => {
                  const file = e.target.files?.[0];
                  // Picking the same file again after a cancelled upload still fires onChange.
                  e.target.value = "";
                  if (file && picking.current) setUpload({ name: picking.current, file });
                }}
              />
            ) : null}
          </fieldset>
        ) : null}
        {fields.some((field) => field.type !== ConnectionCustomType.FILE) ? (
          <CustomTemplates
            templates={templates}
            fields={fields}
            showPlain={mayUpload}
            bounded={bounded}
            nameError={nameError}
            onChange={setEditedTemplates}
          />
        ) : null}
      </form>
    </Sheet>
  );
}

function validFilePath(path: string): boolean {
  const parts = path.slice(1).split("/");
  const control = [...path].some((ch) => ch.charCodeAt(0) < 32 || ch.charCodeAt(0) === 127);
  return (
    path.startsWith("/") &&
    !path.includes(":") &&
    !control &&
    parts.every((part) => part !== "" && part !== "." && part !== "..") &&
    !["dev", "proc", "sys"].includes(parts[0] ?? "")
  );
}
