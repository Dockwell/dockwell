// SPDX-License-Identifier: AGPL-3.0-only

import { ChangeService, ImageService, type Project } from "@dockwell/api";
import { Button, Panel, SelectField, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { type FormEvent, useState } from "react";

import { MayEdit } from "../auth/MayEdit";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useRegistryLogins } from "../registries/registries";
import { useFleetView } from "../servers/useFleet";
import type { ProjectView } from "./useProjects";

export function ProjectBuildSettings({ view }: { view: ProjectView }) {
  const { t } = useLingui();
  const fleet = useFleetView();
  const may = useMay();
  const offer = may(ChangeService.method.proposeChange, { install: true });
  const { buildServer, buildRegistry } = view.project;
  if (!fleet.fleet && !buildServer && !buildRegistry) return null;

  return (
    <Panel title={t`Git builds`}>
      <MayEdit offer={offer}>
        <BuildServerForm key={`server:${view.id}:${view.project.revision}`} view={view} servers={fleet.servers ?? []} />
        <BuildRegistryForm key={`registry:${view.id}:${view.project.revision}`} view={view} />
      </MayEdit>
    </Panel>
  );
}

function BuildServerForm({ view, servers }: { view: ProjectView; servers: readonly { id: string; name: string }[] }) {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const saved = view.project.buildServer?.selection;
  // Saved by its ID, which a rename leaves as it is (ADR 0128); one saved by its name before is the server of that name.
  const savedChoice =
    saved?.case === "server"
      ? (servers.find((s) => s.id === saved.value || s.name === saved.value)?.id ?? saved.value)
      : "";
  const savedSelector = saved?.case === "selector" ? saved.value : "";
  const [picked, setChoice] = useState<string>();
  const choice = picked ?? (savedSelector ? "@selector" : savedChoice);
  const [selector, setSelector] = useState(savedSelector);
  const value = selector.trim();
  const changed =
    choice === "@selector" ? value !== savedSelector && value !== "" : choice !== savedChoice || savedSelector !== "";
  const review = (event: FormEvent) => {
    event.preventDefault();
    if (!changed) return;
    const selection: NonNullable<Project["buildServer"]>["selection"] =
      choice === "@selector"
        ? { case: "selector", value }
        : choice
          ? { case: "server", value: choice }
          : { case: undefined };
    sheet.open({
      kind: "propose",
      summary: t`Change the build server for ${view.label}`,
      edits: [
        {
          resource: { kind: "project", name: view.name },
          spec: {
            kind: { case: "project", value: { displayName: view.project.displayName, buildServer: { selection } } },
          },
        },
      ],
    });
  };
  const choices = servers.map((s) => ({ value: s.id, label: s.name }));
  if (savedChoice && !choices.some((option) => option.value === savedChoice)) {
    // A server it was set to that's left the fleet: said so, with enough of its ID to tell which.
    choices.push({
      value: savedChoice,
      label: savedChoice.startsWith("srv_")
        ? t`Removed server ${shortServerId(savedChoice)}`
        : t`No server named ${savedChoice}`,
    });
  }
  return (
    <form className="project-build-form" id="build-server" onSubmit={review}>
      <SelectField
        label={t`Build server`}
        hint={t`Automatic uses the app’s first placed server or an eligible labelled builder for several replicas.`}
        options={[
          { value: "", label: t`Automatic` },
          ...choices,
          { value: "@selector", label: t`Match server labels` },
        ]}
        value={choice}
        onChange={(event) => setChoice(event.target.value)}
      />
      {choice === "@selector" ? (
        <TextField
          label={t`Server labels`}
          placeholder="role:builder"
          value={selector}
          onChange={(event) => setSelector(event.target.value)}
        />
      ) : null}
      <Button type="submit" disabled={!changed}>
        <Trans>Review build server</Trans>
      </Button>
    </form>
  );
}

function BuildRegistryForm({ view }: { view: ProjectView }) {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const may = useMay();
  const saved = view.project.buildRegistry;
  const [repository, setRepository] = useState(saved?.repository ?? "");
  const [login, setLogin] = useState(saved?.login ?? "");
  const logins =
    useRegistryLogins({ project: view.id }, may(ImageService.method.listRegistryLogins).allowed).data?.logins ?? [];
  const repo = repository.trim();
  const changed = repo !== (saved?.repository ?? "") || login !== (saved?.login ?? "");
  const valid = Boolean(repo) === Boolean(login);
  const review = (event: FormEvent) => {
    event.preventDefault();
    if (!changed || !valid) return;
    sheet.open({
      kind: "propose",
      summary: t`Change the build registry for ${view.label}`,
      edits: [
        {
          resource: { kind: "project", name: view.name },
          spec: {
            kind: {
              case: "project",
              value: { displayName: view.project.displayName, buildRegistry: { repository: repo, login } },
            },
          },
        },
      ],
    });
  };
  const choices = logins.map((entry) => ({ value: entry.name, label: `${entry.name} · ${entry.registry}` }));
  if (saved?.login && !choices.some((option) => option.value === saved.login)) {
    choices.push({ value: saved.login, label: saved.login });
  }
  return (
    <form className="project-build-form" id="build-registry" onSubmit={review}>
      <TextField
        label={t`Build registry repository`}
        hint={t`Use a private repository without a tag to deliver images when the mesh is unavailable.`}
        placeholder="registry.example.com/team/images"
        value={repository}
        onChange={(event) => {
          setRepository(event.target.value);
          if (!event.target.value.trim()) setLogin("");
        }}
      />
      <SelectField
        label={t`Registry login`}
        hint={t`Choose a saved login with permission to push to this repository.`}
        options={[{ value: "", label: t`Choose a login` }, ...choices]}
        value={login}
        onChange={(event) => setLogin(event.target.value)}
      />
      <Button type="submit" disabled={!changed || !valid}>
        <Trans>Review build registry</Trans>
      </Button>
    </form>
  );
}

/** Enough of a server's ID to tell it from another, as "srv_01M8T9…". */
export function shortServerId(serverId: string): string {
  return serverId.length > 10 ? `${serverId.slice(0, 10)}…` : serverId;
}
