// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  type ApplyChangeRequest,
  type Change,
  ChangeSchema,
  ChangeState,
  CheckComposeResponseSchema,
  Connection,
  type DetectBuildRequest,
  DetectionProblem,
  EntrySchema,
  FileType,
  HostAccessKind,
  ImageAnswer,
  ImageBuild_Builder,
  type ImportComposeRequest,
  type InstallCatalogEntryRequest,
  PlanAction,
  type ProposeChangeRequest,
  RestartPolicy,
  StepProgressSchema,
  StepState,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { expectAccessible } from "../../test/a11y";
import { anApp, places, projectPlaces, SERVER } from "../../test/apps";
import { catalogPages } from "../../test/catalog";
import { moved, watched } from "../../test/changes";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, sample, snapshotComplete } from "../../test/servers";

const hz1 = aServer({ id: SERVER, name: "hz-1" });

function planned(fields: Partial<Change> = {}): Change {
  return Object.assign(
    create(ChangeSchema, {
      id: "chg_new",
      summary: "Run nginx:1.27 as nginx",
      state: ChangeState.PLANNED,
      plan: {
        fingerprint: "feedfacefeedfacefeedfacefeedface",
        summary: { create: 1 },
        resources: [
          {
            id: "svc_nginx",
            resource: { kind: "service", scope: "env_prod", name: "nginx" },
            action: PlanAction.CREATE,
          },
        ],
      },
    }),
    fields,
  );
}

function api(more: Api = {}, ...servers: ReturnType<typeof aServer>[]): Api {
  const watch = feed<WatchServersResponse>();
  watch.push(...(servers.length ? servers : [hz1]).map(changed), snapshotComplete);
  return {
    resources: places(),
    services: { listServices: () => ({}), listServiceRevisions: () => ({}) },
    servers: { watchServers: watch.stream },
    ...more,
    // A repository answers with one branch unless a test says otherwise, as nothing
    // reads how it builds until it is there.
    builds: { listRepositoryBranches: () => ({ branches: ["main"], defaultBranch: "main" }), ...more.builds },
  };
}

async function openImage(apiImpl: Api) {
  const rendered = renderAt("/apps/new?source=image", apiImpl);
  const sheet = await screen.findByRole("dialog", { name: "New app" });
  return { ...rendered, sheet };
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("New app, from Git", () => {
  it("is a step away from an image, and asks for the repository and its branch, and builds with its Dockerfile unless you change that", async () => {
    const user = userEvent.setup();
    const { container, router } = renderAt("/apps/new", api());
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    // The catalog is where most apps start, so New app opens on it, with Git a step away (#617).
    expect(within(sheet).getByRole("radio", { name: "Catalog" })).toBeChecked();
    await user.click(within(sheet).getByRole("radio", { name: "Git" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ source: "git" }));
    expect(within(sheet).getByRole("radio", { name: "Git" })).toBeChecked();
    expect(within(sheet).getByLabelText("Repository")).toHaveFocus();
    expect(within(sheet).getByLabelText("Branch")).toHaveValue("");
    const build = within(sheet).getByRole("status", { name: "Build" });
    expect(within(build).getByText("Dockerfile or Railpack", { exact: true })).toBeVisible();
    expect(within(build).getByText("detected from the repository", { exact: true })).toBeVisible();
    expect(within(sheet).queryByLabelText("Build arguments")).not.toBeInTheDocument();
    await user.click(within(sheet).getByRole("button", { name: "Change" }));
    expect(within(sheet).getByRole("radio", { name: "Auto" })).toBeChecked();
    await user.type(within(sheet).getByLabelText(/^Folder/), "web");
    expect(within(sheet).getByLabelText(/^Dockerfile/)).toBeVisible();
    expect(within(sheet).getByLabelText(/^Start command/)).toBeVisible();
    expect(within(sheet).getByLabelText("Build arguments")).toBeVisible();
    // A Dockerfile build takes no commands, and Railpack no Dockerfile.
    await user.click(within(sheet).getByRole("radio", { name: "Dockerfile" }));
    expect(within(sheet).queryByLabelText(/^Start command/)).not.toBeInTheDocument();
    await user.click(within(sheet).getByRole("radio", { name: "Railpack" }));
    expect(within(sheet).queryByLabelText(/^Dockerfile/)).not.toBeInTheDocument();
    await expectAccessible(container);
  });

  it("reads how the repository builds as you type, and says what Railpack found", async () => {
    const user = userEvent.setup();
    const asked: DetectBuildRequest[] = [];
    const { container } = renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: (req) => {
            asked.push(req);
            return {
              commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
              ref: "main",
              serverName: "hz-1",
              detection: {
                builder: ImageBuild_Builder.RAILPACK,
                railpackVersion: "0.43.0",
                providers: ["node"],
                packages: [
                  { name: "node", requested: "22", resolved: "22.23.4", source: "package.json > engines > node" },
                ],
                steps: [
                  { name: "install", commands: ["npm install"] },
                  { name: "build", commands: ["npm run build"] },
                ],
                startCommand: "npm run start",
                warnings: ["No node package manager detected, using npm"],
              },
            };
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/storefront");
    await user.type(within(sheet).getByLabelText("Branch"), "main");
    const row = within(sheet).getByRole("status", { name: "Build" });
    await waitFor(() => expect(row).toHaveTextContent("Railpack · Node 22detected"), { timeout: 3000 });
    expect(sheet).toHaveTextContent(
      "Runs npm install, npm run build, then starts with npm run start. Railpack says: No node package manager detected, using npm.",
    );
    // Read once the typing settles, not at each key.
    expect(asked.length).toBe(1);
    expect(asked[0]?.build?.source).toMatchObject({
      case: "git",
      value: { url: "github.com/acme/storefront", ref: "main" },
    });
    await expectAccessible(container);
  });

  it("says the Dockerfile it found, and what it starts from", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            ref: "main",
            serverName: "hz-1",
            detection: {
              builder: ImageBuild_Builder.DOCKERFILE,
              dockerfile: "Dockerfile",
              baseImage: "node:22-alpine",
            },
          }),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/search-ui");
    await waitFor(
      () =>
        expect(within(sheet).getByRole("status", { name: "Build" })).toHaveTextContent(
          "Dockerfile · node:22-alpinedetected",
        ),
      { timeout: 3000 },
    );
  });

  it("picks the login a private base image pulls with, which the build can do without", async () => {
    const user = userEvent.setup();
    const proposed: ProposeChangeRequest[] = [];
    const asked: string[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            ref: "main",
            serverName: "hz-1",
            detection: {
              builder: ImageBuild_Builder.DOCKERFILE,
              dockerfile: "Dockerfile",
              baseImage: "ghcr.io/acme/base:1.0",
            },
          }),
        },
        images: {
          getImage: (req) => {
            asked.push(`${req.reference}${req.anonymous ? " as anyone" : ""}`);
            return { answer: ImageAnswer.NOT_FOUND };
          },
          listRegistryLogins: () => ({
            logins: [
              { name: "ghcr-ci", registry: "ghcr.io" },
              { name: "hub", registry: "docker.io" },
            ],
          }),
        },
        changes: {
          proposeChange: (req) => {
            proposed.push(req);
            return { change: planned() };
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/search-ui");
    // The only login for its registry is picked, and the field says what that gives.
    const pick = await within(sheet).findByRole("combobox", { name: "Pull ghcr.io images with" }, { timeout: 3000 });
    await waitFor(() => expect(pick).toHaveValue("ghcr-ci"));
    expect(asked).toContain("ghcr.io/acme/base:1.0 as anyone");
    expect(
      within(pick)
        .getAllByRole("option")
        .map((o) => o.textContent),
    ).toEqual(["No login", "ghcr-ci"]);
    expect(sheet).toHaveTextContent("Its Dockerfile can read any image the login can.");
    const loginsOf = () => {
      const spec = proposed.at(-1)?.edits[0]?.spec?.kind;
      return spec?.case === "service" ? spec.value.build?.registryLogins : undefined;
    };
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed.length).toBe(1));
    expect(loginsOf()).toEqual(["ghcr-ci"]);
  });

  it("builds with no login once you pick none", async () => {
    const user = userEvent.setup();
    const proposed: ProposeChangeRequest[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            ref: "main",
            serverName: "hz-1",
            detection: {
              builder: ImageBuild_Builder.DOCKERFILE,
              dockerfile: "Dockerfile",
              baseImage: "ghcr.io/acme/base:1.0",
            },
          }),
        },
        images: {
          getImage: () => ({ answer: ImageAnswer.NOT_FOUND }),
          listRegistryLogins: () => ({ logins: [{ name: "ghcr-ci", registry: "ghcr.io" }] }),
        },
        changes: {
          proposeChange: (req) => {
            proposed.push(req);
            return { change: planned() };
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/search-ui");
    const pick = await within(sheet).findByRole("combobox", { name: "Pull ghcr.io images with" }, { timeout: 3000 });
    await waitFor(() => expect(pick).toHaveValue("ghcr-ci"));
    await user.selectOptions(pick, "");
    // Left as you left it: the only login isn't picked again.
    await new Promise((r) => setTimeout(r, 50));
    expect(pick).toHaveValue("");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed.length).toBe(1));
    const spec = proposed[0]?.edits[0]?.spec?.kind;
    expect(spec?.case === "service" ? spec.value.build?.registryLogins : undefined).toEqual([]);
  });

  it("offers no login for a base image anyone can pull", async () => {
    const user = userEvent.setup();
    let listed = 0;
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            ref: "main",
            serverName: "hz-1",
            detection: {
              builder: ImageBuild_Builder.DOCKERFILE,
              dockerfile: "Dockerfile",
              baseImage: "node:22-alpine",
            },
          }),
        },
        images: {
          getImage: () => ({ answer: ImageAnswer.FOUND, digest: `sha256:${"2".repeat(64)}` }),
          listRegistryLogins: () => {
            listed++;
            return { logins: [{ name: "hub", registry: "docker.io" }] };
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/search-ui");
    await waitFor(
      () =>
        expect(within(sheet).getByRole("status", { name: "Build" })).toHaveTextContent("Dockerfile · node:22-alpine"),
      { timeout: 3000 },
    );
    await new Promise((r) => setTimeout(r, 50));
    expect(within(sheet).queryByRole("combobox", { name: /images with$/ })).toBeNull();
    expect(listed).toBe(0);
  });

  it("checks the repository as you type, offers its branches to choose, and takes its port from what the build exposes", async () => {
    const user = userEvent.setup();
    const proposed: ProposeChangeRequest[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          listRepositoryBranches: (req) => {
            expect(req.url).toBe("github.com/acme/search-ui");
            return { branches: ["main", "fix/cart", "next"], defaultBranch: "main" };
          },
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            ref: "main",
            serverName: "hz-1",
            detection: {
              builder: ImageBuild_Builder.DOCKERFILE,
              dockerfile: "Dockerfile",
              baseImage: "node:22-alpine",
              exposedPorts: [8080, 9090],
            },
          }),
        },
        changes: {
          proposeChange: (req) => {
            proposed.push(req);
            return { change: planned() };
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    // Before there is a repository to ask, a branch is typed, as a power user's still is.
    expect(within(sheet).getByRole("textbox", { name: "Branch" })).toBeVisible();
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/search-ui");
    // A state beside the field, and no paragraph about what a repository has to be.
    await within(sheet).findByText("Public · 3 branches", {}, { timeout: 3000 });
    expect(sheet).not.toHaveTextContent("Pushes don't deploy yet");
    const branch = within(sheet).getByRole("combobox", { name: "Branch" });
    expect(
      within(branch)
        .getAllByRole("option")
        .map((o) => o.textContent),
    ).toEqual(["main (default)", "fix/cart", "next"]);
    // A branch's name is left to no translation, and the words beside the default one aren't (#975's review, M2).
    expect(
      within(branch)
        .getAllByRole("option")
        .map((o) => o.getAttribute("translate")),
    ).toEqual([null, "no", "no"]);
    expect(branch).not.toHaveAttribute("translate");
    expect(branch).toHaveValue("");
    // The port the Dockerfile exposes goes in the app, with a free one on the server.
    await waitFor(() => expect(within(sheet).getByLabelText("In the app")).toHaveValue("8080"), { timeout: 3000 });
    expect(within(sheet).getByLabelText("On the server")).toHaveValue("8080");
    await user.selectOptions(branch, "next");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed.length).toBe(1));
    const spec = proposed[0]?.edits[0]?.spec?.kind;
    expect(spec?.case === "service" ? spec.value.build?.source : undefined).toMatchObject({
      case: "git",
      value: { url: "github.com/acme/search-ui", ref: "next" },
    });
    expect(spec?.case === "service" && spec.value.runs.case === "app" ? spec.value.runs.value.ports : []).toMatchObject(
      [{ hostPort: 8080, containerPort: 8080 }],
    );
  });

  it("offers the repositories the project's GitHub App reaches, and reads a private one through it", async () => {
    const user = userEvent.setup();
    const branchesFor: string[] = [];
    const detected: DetectBuildRequest[] = [];
    const proposed: ProposeChangeRequest[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        gitProviders: {
          listGitProviders: () => ({
            apps: [{ id: "gha_1", name: "dockwell-deploy", installations: [{ id: 7n, account: "acme" }] }],
          }),
          listGitRepositories: (req) => {
            expect(req.project).toBe("prj_1");
            return {
              repositories: [
                { fullName: "acme/api", url: "https://github.com/acme/api", defaultBranch: "trunk", account: "acme" },
                {
                  fullName: "acme/web",
                  url: "https://github.com/acme/web",
                  private: true,
                  defaultBranch: "main",
                  account: "acme",
                },
              ],
            };
          },
        },
        builds: {
          listRepositoryBranches: (req) => {
            branchesFor.push(req.project);
            return { branches: ["main", "next"], defaultBranch: "main", gitLogin: "dockwell-deploy/7" };
          },
          detectBuild: (req) => {
            detected.push(req);
            return {
              commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
              ref: "main",
              serverName: "hz-1",
              detection: { builder: ImageBuild_Builder.DOCKERFILE, dockerfile: "Dockerfile", exposedPorts: [8080] },
            };
          },
        },
        changes: {
          proposeChange: (req) => {
            proposed.push(req);
            // The plan pins the installation, and its build line names the account.
            return {
              change: create(ChangeSchema, {
                id: "chg_new",
                summary: "Build acme/web as web",
                state: ChangeState.PLANNED,
                plan: {
                  fingerprint: "feedfacefeedfacefeedfacefeedface",
                  summary: { create: 1 },
                  resources: [
                    {
                      id: "svc_web",
                      resource: { kind: "service", scope: "env_prod", name: "web" },
                      action: PlanAction.CREATE,
                    },
                  ],
                  servers: [
                    {
                      serverId: SERVER,
                      serverName: "hz-1",
                      steps: [
                        {
                          resource: { kind: "service", scope: "env_prod", name: "web" },
                          action: PlanAction.CREATE,
                          build: {
                            url: "https://github.com/acme/web",
                            ref: "main",
                            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
                            gitLogin: "dockwell-deploy/7",
                          },
                        },
                      ],
                    },
                  ],
                },
              }),
            };
          },
          discardChange: () => ({}),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    // Focusing the field lists what the installation reaches: a pick, not a URL to type.
    const field = await within(sheet).findByRole("combobox", { name: "Repository" });
    await user.click(field);
    const list = await within(sheet).findByRole("listbox", { name: "Repositories" });
    expect(
      within(list)
        .getAllByRole("option")
        .map((o) => o.textContent),
    ).toEqual(["acme/api", "acme/webPrivate"]);
    // Typing narrows them by name.
    await user.type(field, "web");
    expect(within(list).getAllByRole("option")).toHaveLength(1);
    await user.click(within(list).getByRole("option", { name: /acme\/web/ }));
    expect(field).toHaveValue("https://github.com/acme/web");
    // Its branches, read for the project through its installation, and the state says so.
    await within(sheet).findByText("Private, through acme · 2 branches", {}, { timeout: 3000 });
    expect(branchesFor).toContain("prj_1");
    await waitFor(() => expect(detected.length).toBeGreaterThan(0), { timeout: 3000 });
    expect(detected.at(-1)?.project).toBe("prj_1");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed.length).toBe(1));
    // The plan picks the installation, as the edit names none, and says which.
    const spec = proposed[0]?.edits[0]?.spec?.kind;
    expect(spec?.case === "service" ? spec.value.build?.gitLogin : "?").toBe("");
    const review = await screen.findByRole("dialog", { name: "Review plan" });
    await waitFor(() =>
      expect(review).toHaveTextContent(
        "Builds github.com/acme/web at 8be41d2 (main) on hz-1 first, through the GitHub App on acme. If the build fails, what runs stays as it is.",
      ),
    );
  });

  it("lists GitLab connection projects alongside GitHub repositories, prefers the connection over a matching deploy key, and names it in the plan", async () => {
    const user = userEvent.setup();
    const branchesFor: { project: string; gitLogin: string }[] = [];
    const proposed: ProposeChangeRequest[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        resources: {
          listResources: () => ({
            resources: [
              { id: "prj_1", resource: { kind: "project", name: "default" } },
              { id: "env_prod", resource: { kind: "environment", scope: "prj_1", name: "production" } },
            ],
          }),
        },
        gitProviders: {
          listGitProviders: () => ({
            apps: [{ id: "gha_1", name: "dockwell-deploy", installations: [{ id: 7n, account: "acme" }] }],
            gitlabConnections: [{ id: "glc_1", name: "team-gitlab", url: "https://gitlab.example.com", state: 1 }],
          }),
          listGitRepositories: () => ({
            repositories: [
              { fullName: "acme/api", url: "https://github.com/acme/api", private: false, account: "acme" },
            ],
          }),
          listGitLabProjects: () => ({
            connections: [{ name: "team-gitlab", url: "https://gitlab.example.com", state: 1 }],
            projects: [
              {
                pathWithNamespace: "acme/private-web",
                url: "https://gitlab.example.com/acme/private-web",
                connectionName: "team-gitlab",
                defaultBranch: "main",
              },
            ],
          }),
        },
        gitKeys: {
          listGitDeployKeys: () => ({
            keys: [
              {
                id: "gdk_1",
                name: "gl-overlap",
                project: "prj_1",
                repository: "git@gitlab.example.com:acme/private-web.git",
                gitLogin: "ssh:gl-overlap",
                hostKeyPinned: true,
              },
            ],
          }),
        },
        builds: {
          listRepositoryBranches: (req) => {
            branchesFor.push({ project: req.project, gitLogin: req.gitLogin });
            return { branches: ["main", "staging"], defaultBranch: "main", gitLogin: "gitlab:team-gitlab" };
          },
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            ref: "main",
            serverName: "hz-1",
            detection: { builder: ImageBuild_Builder.DOCKERFILE, dockerfile: "Dockerfile", exposedPorts: [8080] },
          }),
        },
        changes: {
          proposeChange: (req) => {
            proposed.push(req);
            return {
              change: create(ChangeSchema, {
                id: "chg_gl_new",
                summary: "Build acme/private-web as private-web",
                state: ChangeState.PLANNED,
                plan: {
                  fingerprint: "feedfacefeedfacefeedfacefeedface",
                  summary: { create: 1 },
                  resources: [
                    {
                      id: "svc_private_web",
                      resource: { kind: "service", scope: "env_prod", name: "private-web" },
                      action: PlanAction.CREATE,
                    },
                  ],
                  servers: [
                    {
                      serverId: SERVER,
                      serverName: "hz-1",
                      steps: [
                        {
                          resource: { kind: "service", scope: "env_prod", name: "private-web" },
                          action: PlanAction.CREATE,
                          build: {
                            url: "https://gitlab.example.com/acme/private-web",
                            ref: "main",
                            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
                            gitLogin: "gitlab:team-gitlab",
                          },
                        },
                      ],
                    },
                  ],
                },
              }),
            };
          },
          discardChange: () => ({}),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const field = await within(sheet).findByRole("combobox", { name: "Repository" });
    await user.click(field);
    const list = await within(sheet).findByRole("listbox", { name: "Repositories" });
    expect(within(list).getByRole("group", { name: "GitLab · team-gitlab" })).toBeVisible();
    const glOption = within(list).getByRole("option", { name: /acme\/private-web/ });
    expect(glOption).toHaveTextContent("Uses GitLab, not gl-overlap");
    await user.click(glOption);
    expect(field).toHaveValue("https://gitlab.example.com/acme/private-web");
    await within(sheet).findByText(
      "Through GitLab (team-gitlab, preferred over deploy key gl-overlap) · 2 branches",
      {},
      { timeout: 3000 },
    );
    expect(branchesFor).toContainEqual({ project: "prj_1", gitLogin: "gitlab:team-gitlab" });
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed.length).toBe(1));
    const spec = proposed[0]?.edits[0]?.spec?.kind;
    expect(spec?.case === "service" ? spec.value.build?.gitLogin : "?").toBe("gitlab:team-gitlab");
    const review = await screen.findByRole("dialog", { name: "Review plan" });
    await waitFor(() =>
      expect(review).toHaveTextContent(
        "Builds gitlab.example.com/acme/private-web at 8be41d2 (main) on hz-1 first, through GitLab connection team-gitlab. If the build fails, what runs stays as it is.",
      ),
    );
  });

  it("takes a free port on the server when another app holds the one the build exposes", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=git",
      api({
        services: {
          listServices: () => ({
            services: [anApp("shop", "ghcr.io/acme/shop:1.4", { ports: [{ hostPort: 8080, containerPort: 80 }] })],
          }),
          listServiceRevisions: () => ({}),
        },
        builds: {
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            ref: "main",
            serverName: "hz-1",
            detection: { builder: ImageBuild_Builder.DOCKERFILE, dockerfile: "Dockerfile", exposedPorts: [8080] },
          }),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/search-ui");
    await waitFor(() => expect(within(sheet).getByLabelText("In the app")).toHaveValue("8080"), { timeout: 3000 });
    expect(within(sheet).getByLabelText("On the server")).toHaveValue("8081");
  });

  it("says at the repository's own field that it can't be read, once, and still takes a branch you type", async () => {
    const user = userEvent.setup();
    const detected: unknown[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          listRepositoryBranches: () => {
            throw new ConnectError(
              "there's no repository at github.com/acme/gone. Check the URL",
              Code.FailedPrecondition,
            );
          },
          detectBuild: (req) => {
            detected.push(req);
            return {};
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/gone");
    await within(sheet).findByText(
      "There's no repository at github.com/acme/gone. Check the URL.",
      {},
      { timeout: 3000 },
    );
    expect(within(sheet).getByRole("textbox", { name: "Branch" })).toBeVisible();
    // The build's row doesn't ask a server to read what isn't there, or say it again.
    expect(within(sheet).getByRole("status", { name: "Build" })).not.toHaveTextContent("Couldn't read the repository");
    expect(detected).toEqual([]);
  });

  // A name an app had before goes on counting its revisions, so the new app's first
  // build is the one after where its plan starts.
  it.each([
    { base: 0n, want: "1", what: "a new name" },
    { base: 2n, want: "3", what: "the name of an app that was deleted" },
  ])("lands on the app's build once it is applied, where its log is, under $what", async ({ base, want }) => {
    const user = userEvent.setup();
    const watch = feed<WatchChangeResponse>();
    const change = () => {
      const c = planned();
      const r = c.plan?.resources[0];
      if (r) r.baseRevision = base;
      return c;
    };
    const { router } = renderAt(
      "/apps/new?source=git",
      api({
        changes: {
          proposeChange: () => ({ change: change() }),
          watchChange: watch.stream,
          applyChange: () => ({ change: planned({ state: ChangeState.APPLYING }) }),
          discardChange: () => ({}),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/nginx");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    const plan = await screen.findByRole("dialog", { name: "Review plan" });
    await user.click(within(plan).getByRole("button", { name: /Apply plan/ }));
    watch.push(watched(moved(change(), { state: ChangeState.APPLIED })));
    const done = await screen.findByRole("dialog", { name: "nginx is deployed" });
    await user.click(within(done).getByRole("button", { name: "Open nginx" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/apps/svc_nginx/deployments"));
    expect(router.state.location.search).toEqual({ revision: want });
  });

  it("keeps a typed tag as it's typed, though a branch begins the same way", async () => {
    const user = userEvent.setup();
    const proposed: ProposeChangeRequest[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        builds: { listRepositoryBranches: () => ({ branches: ["main", "release"], defaultBranch: "main" }) },
        changes: {
          proposeChange: (req) => {
            proposed.push(req);
            return { change: planned() };
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/web");
    await within(sheet).findByText("Public · 2 branches", {}, { timeout: 3000 });
    await user.click(within(sheet).getByRole("button", { name: "Change" }));
    const tag = within(sheet).getByLabelText(/^Tag or commit/);
    await user.type(tag, "release-2026.11");
    expect(tag).toHaveValue("release-2026.11");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed.length).toBe(1));
    const spec = proposed[0]?.edits[0]?.spec?.kind;
    expect(spec?.case === "service" ? spec.value.build?.source : undefined).toMatchObject({
      case: "git",
      value: { ref: "release-2026.11" },
    });
  });

  it("follows another repository: its port in place of the one the panel filled, and its default branch", async () => {
    const user = userEvent.setup();
    const repos: Record<string, { branches: string[]; exposed: number[] }> = {
      "github.com/acme/shop": { branches: ["main", "next"], exposed: [8080] },
      "github.com/acme/blog": { branches: ["main"], exposed: [3000] },
      "github.com/acme/docs": { branches: ["main", "draft"], exposed: [] },
    };
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          listRepositoryBranches: (req) => ({ branches: repos[req.url]?.branches ?? [], defaultBranch: "main" }),
          detectBuild: (req) => {
            const url = req.build?.source.case === "git" ? req.build.source.value.url : "";
            return {
              commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
              ref: "main",
              serverName: "hz-1",
              detection: {
                builder: ImageBuild_Builder.DOCKERFILE,
                dockerfile: "Dockerfile",
                exposedPorts: repos[url]?.exposed ?? [],
              },
            };
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const repository = within(sheet).getByLabelText("Repository");
    await user.type(repository, "github.com/acme/shop");
    await within(sheet).findByText("Public · 2 branches", {}, { timeout: 3000 });
    await user.selectOptions(within(sheet).getByRole("combobox", { name: "Branch" }), "next");
    await waitFor(() => expect(within(sheet).getByLabelText("In the app")).toHaveValue("8080"), { timeout: 3000 });
    // Another repository: its own port in place of the filled one, and next, which it hasn't, goes.
    await user.clear(repository);
    await user.type(repository, "github.com/acme/blog");
    await waitFor(() => expect(within(sheet).getByLabelText("In the app")).toHaveValue("3000"), { timeout: 4000 });
    expect(within(sheet).getAllByLabelText("In the app")).toHaveLength(1);
    expect(within(sheet).queryByRole("combobox", { name: "Branch" })).not.toBeInTheDocument();
    expect(within(sheet).getByRole("textbox", { name: "Branch" })).toHaveValue("");
    // One that exposes nothing takes the filled port away.
    await user.clear(repository);
    await user.type(repository, "github.com/acme/docs");
    await waitFor(() => expect(within(sheet).queryByLabelText("In the app")).not.toBeInTheDocument(), {
      timeout: 4000,
    });
  });

  it("keeps a port someone typed when the next repository exposes another", async () => {
    const user = userEvent.setup();
    let exposed = [8080];
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            ref: "main",
            serverName: "hz-1",
            detection: { builder: ImageBuild_Builder.DOCKERFILE, dockerfile: "Dockerfile", exposedPorts: exposed },
          }),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const repository = within(sheet).getByLabelText("Repository");
    await user.type(repository, "github.com/acme/shop");
    const host = await within(sheet).findByLabelText("On the server", {}, { timeout: 3000 });
    await user.clear(host);
    await user.type(host, "9000");
    exposed = [3000];
    await user.clear(repository);
    await user.type(repository, "github.com/acme/blog");
    await within(sheet).findByText(/Dockerfile/, { selector: ".git-build-headline" }, { timeout: 4000 });
    expect(within(sheet).getByLabelText("On the server")).toHaveValue("9000");
    expect(within(sheet).getByLabelText("In the app")).toHaveValue("8080");
  });

  it("offers to check a repository again when it didn't answer, and not when its URL can't be one", async () => {
    const user = userEvent.setup();
    let asks = 0;
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          listRepositoryBranches: (req) => {
            asks++;
            if (req.url.includes("bad"))
              throw new ConnectError("a repository's URL can't have a ? in it", Code.InvalidArgument);
            if (asks === 1)
              throw new ConnectError("github.com/acme/web didn't answer within 10s", Code.FailedPrecondition);
            return { branches: ["main"], defaultBranch: "main" };
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const repository = within(sheet).getByLabelText("Repository");
    await user.type(repository, "github.com/acme/web");
    await user.click(await within(sheet).findByRole("button", { name: "Check again" }, { timeout: 3000 }));
    await within(sheet).findByText("Public · 1 branch", {}, { timeout: 3000 });
    await user.clear(repository);
    await user.type(repository, "github.com/acme/bad");
    await within(sheet).findByText(/can't have a \? in it/, {}, { timeout: 3000 });
    expect(within(sheet).queryByRole("button", { name: "Check again" })).not.toBeInTheDocument();
  });

  it("says when Railpack can't tell how to build it, and what to do", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            serverName: "hz-1",
            detection: {
              builder: ImageBuild_Builder.RAILPACK,
              error:
                "Railpack could not determine how to build the app.\n\nThe following languages are supported:\n- Node",
              problem: DetectionProblem.NO_PROVIDER,
            },
          }),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/docs");
    await waitFor(
      () =>
        expect(within(sheet).getByRole("status", { name: "Build" })).toHaveTextContent(
          "Railpack can't tell how to build it",
        ),
      { timeout: 3000 },
    );
    expect(sheet).toHaveTextContent(
      "Railpack could not determine how to build the app. Add a Dockerfile, or set both a build command and a start command under Change.",
    );
  });

  it("reads the repository on the server chosen at once, and again on another you choose", async () => {
    const user = userEvent.setup();
    const read: string[] = [];
    renderAt(
      "/apps/new?source=git",
      api(
        {
          builds: {
            detectBuild: (req) => {
              read.push(req.server);
              return {
                commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
                serverName: "hz-2",
                detection: {
                  builder: ImageBuild_Builder.DOCKERFILE,
                  dockerfile: "Dockerfile",
                  baseImage: "node:22-alpine",
                },
              };
            },
          },
        },
        hz1,
        aServer({ id: "srv_2", name: "hz-2" }),
      ),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/web");
    const status = within(sheet).getByRole("status", { name: "Build" });
    await waitFor(() => expect(status).toHaveTextContent("Dockerfile · node:22-alpine"), { timeout: 3000 });
    expect(read).toEqual(["srv_1"]);
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    await user.click(within(runsOn).getByRole("button", { name: "Change where it runs" }));
    await user.click(within(runsOn).getByRole("checkbox", { name: "hz-1" }));
    expect(within(status).getByText("detected once you choose a server", { exact: true })).toBeVisible();
    await user.click(within(runsOn).getByRole("checkbox", { name: "hz-2" }));
    await waitFor(() => expect(read).toContain("srv_2"), { timeout: 3000 });
  });

  it("says what to do by what Railpack said: a version it can't find, or nothing that starts the app", async () => {
    const user = userEvent.setup();
    let problem = DetectionProblem.VERSION;
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: () => ({
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            serverName: "hz-1",
            detection: {
              builder: ImageBuild_Builder.RAILPACK,
              error:
                problem === DetectionProblem.VERSION
                  ? "failed to resolve version 99 of node"
                  : "No start command detected. Specify a start command: https://railpack.com/config/file#deploy",
              problem,
              problemTool: problem === DetectionProblem.VERSION ? "node" : "",
            },
          }),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const status = () => within(sheet).getByRole("status", { name: "Build" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/web");
    await waitFor(() => expect(status()).toHaveTextContent("Railpack can't find a version the repository asks for"), {
      timeout: 3000,
    });
    expect(sheet).toHaveTextContent(
      "failed to resolve version 99 of node. Change the version the repository asks for, or set RAILPACK_NODE_VERSION as a build argument under Change.",
    );
    problem = DetectionProblem.NO_START;
    await user.type(within(sheet).getByLabelText("Repository"), "2");
    await waitFor(() => expect(status()).toHaveTextContent("Railpack found nothing that starts the app"), {
      timeout: 3000,
    });
    expect(sheet).toHaveTextContent("Set a start command under Change, or add a start script to the repository.");
    expect(sheet).not.toHaveTextContent("No start command detected");
  });

  it("says when the repository can't be read", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=git",
      api({
        builds: {
          detectBuild: () => {
            throw new ConnectError(
              "github.com/acme/web has no branch or tag mian. Its branches are main",
              Code.FailedPrecondition,
            );
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/web");
    await user.type(within(sheet).getByLabelText("Branch"), "mian");
    await waitFor(
      () =>
        expect(within(sheet).getByRole("status", { name: "Build" })).toHaveTextContent("Couldn't read the repository"),
      { timeout: 3000 },
    );
    expect(sheet).toHaveTextContent("github.com/acme/web has no branch or tag mian. Its branches are main.");
  });

  it("proposes the builder and the commands you chose, and the plan says what Railpack found", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        changes: {
          proposeChange: (req) => {
            proposals.push(req);
            return {
              change: create(ChangeSchema, {
                id: "chg_new",
                summary: "Build github.com/acme/storefront as storefront",
                state: ChangeState.PLANNED,
                plan: {
                  fingerprint: "feedfacefeedfacefeedfacefeedface",
                  summary: { create: 1 },
                  resources: [
                    {
                      id: "svc_storefront",
                      resource: { kind: "service", scope: "env_prod", name: "storefront" },
                      action: PlanAction.CREATE,
                    },
                  ],
                  servers: [
                    {
                      serverId: SERVER,
                      serverName: "hz-1",
                      steps: [
                        {
                          resource: { kind: "service", scope: "env_prod", name: "storefront" },
                          action: PlanAction.CREATE,
                          build: {
                            url: "https://github.com/acme/storefront",
                            ref: "main",
                            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
                            builder: ImageBuild_Builder.RAILPACK,
                            detection: {
                              builder: ImageBuild_Builder.RAILPACK,
                              providers: ["node"],
                              packages: [
                                { name: "node", requested: "22", resolved: "22.23.4", source: "package.json" },
                              ],
                              steps: [{ name: "install", commands: ["npm ci"] }],
                              startCommand: "node server.js",
                            },
                          },
                        },
                      ],
                    },
                  ],
                },
              }),
            };
          },
          discardChange: () => ({}),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/storefront");
    await user.type(within(sheet).getByLabelText("Branch"), "main");
    await user.click(within(sheet).getByRole("button", { name: "Change" }));
    await user.click(within(sheet).getByRole("radio", { name: "Railpack" }));
    await user.type(within(sheet).getByLabelText(/^Start command/), "node server.js");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    const review = await screen.findByRole("dialog", { name: "Review plan" });
    const build = proposals[0]?.edits[0]?.spec?.kind;
    const spec = build?.case === "service" ? build.value.build : undefined;
    expect(spec?.builder).toBe(ImageBuild_Builder.RAILPACK);
    expect(spec?.startCommand).toBe("node server.js");
    expect(spec?.dockerfile).toBe("");
    await waitFor(() =>
      expect(review).toHaveTextContent(
        "Builds github.com/acme/storefront at 8be41d2 (main) on hz-1 first. If the build fails, what runs stays as it is.",
      ),
    );
    expect(review).toHaveTextContent(
      "With Railpack, as Node 22. Runs npm ci, then starts with node server.js. Installs node 22.23.4, from package.json.",
    );
  });

  it("proposes an app that builds, with no image, named after the repository", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    renderAt(
      "/apps/new?source=git",
      api({
        changes: {
          proposeChange: (req) => {
            proposals.push(req);
            return { change: planned() };
          },
          discardChange: () => ({}),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/search-ui.git");
    await user.type(within(sheet).getByLabelText("Branch"), "main");
    expect(within(sheet).getByPlaceholderText("search-ui")).toHaveValue("");
    await user.click(within(sheet).getByRole("button", { name: "Change" }));
    await user.type(within(sheet).getByLabelText("Build arguments"), "NODE_ENV=production");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(proposals[0]?.summary).toBe("Build github.com/acme/search-ui as search-ui");
    const service = proposals[0]?.edits[0]?.spec?.kind;
    expect(service?.case).toBe("service");
    const spec = service?.case === "service" ? service.value : undefined;
    expect(spec?.runs.case === "app" ? spec.runs.value.image : "unset").toBe("");
    expect(spec?.build?.source).toMatchObject({
      case: "git",
      value: { url: "github.com/acme/search-ui.git", ref: "main" },
    });
    expect(spec?.build?.args).toEqual({ NODE_ENV: "production" });
  });

  it("opens Change to say what Railpack couldn't build, at the start command", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=git",
      api({
        changes: {
          proposeChange: () => {
            const err = new ConnectError(
              "Railpack can't tell how to build github.com/acme/docs at 8be41d2 for docs: \"Railpack could not determine how to build the app.\". Add a Dockerfile, or set the build's start command",
              Code.InvalidArgument,
            );
            err.metadata.set("Dockwell-Error", "invalid");
            throw err;
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "github.com/acme/docs");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() =>
      expect(within(sheet).getByLabelText(/^Start command/)).toHaveAccessibleDescription(
        /Railpack can't tell how to build/,
      ),
    );
  });

  it("says at the field what's wrong with the branch", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=git",
      api({
        changes: {
          proposeChange: () => {
            const err = new ConnectError(
              "service/web isn't valid: github.com/acme/web has no branch or tag mian. Its branches are main and dev",
              Code.InvalidArgument,
            );
            err.metadata.set("Dockwell-Error", "invalid");
            throw err;
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.type(within(sheet).getByLabelText("Repository"), "https://github.com/acme/web");
    await user.type(within(sheet).getByLabelText("Branch"), "mian");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() =>
      expect(within(sheet).getByLabelText("Branch")).toHaveAccessibleDescription(/has no branch or tag mian/),
    );
  });
});

describe("New app, from an image", () => {
  it("asks only for the image, with nothing about where it runs on one server", async () => {
    const { sheet, container } = await openImage(api());
    expect(within(sheet).getByLabelText("Image")).toHaveFocus();
    expect(sheet).toHaveAccessibleDescription("Runs on hz-1");
    expect(within(sheet).queryByRole("group", { name: "Runs on" })).not.toBeInTheDocument();
    expect(within(sheet).queryByLabelText("Environment")).not.toBeInTheDocument();
    // The catalog is the first source, a step away (#617).
    expect(within(sheet).getByRole("radio", { name: "Catalog" })).not.toBeChecked();
    expect(within(sheet).getByRole("radio", { name: "Git" })).not.toBeChecked();
    expect(within(sheet).getByRole("radio", { name: "Image" })).toBeChecked();
    expect(within(sheet).getByRole("radio", { name: "Compose" })).toBeVisible();
    // Ports, variables and volumes wait behind a button each.
    expect(within(sheet).queryByLabelText("On the server")).not.toBeInTheDocument();
    await expectAccessible(container);
    await expectAccessible(document.body);
  });

  it("plans it, reviews it, applies with live progress, and ends at the app", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    const applies: ApplyChangeRequest[] = [];
    const watch = feed<WatchChangeResponse>();
    const { sheet, router } = await openImage(
      api({
        changes: {
          proposeChange: (req) => {
            proposals.push(req);
            return { change: planned() };
          },
          watchChange: watch.stream,
          applyChange: (req) => {
            applies.push(req);
            return { change: planned({ state: ChangeState.APPLYING }) };
          },
          discardChange: () => ({}),
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    // The name comes from the image unless you say otherwise.
    expect(within(sheet).getByPlaceholderText("nginx")).toHaveValue("");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));

    const plan = await screen.findByRole("dialog", { name: "Review plan" });
    expect(screen.queryByRole("dialog", { name: "New app" })).not.toBeInTheDocument();
    expect(proposals[0]?.summary).toBe("Run nginx:1.27 as nginx");
    expect(proposals[0]?.edits[0]?.resource).toMatchObject({ kind: "service", name: "nginx", scope: "" });
    expect(proposals[0]?.edits[0]?.servers).toEqual([]);

    await user.click(within(plan).getByRole("button", { name: /Apply plan/ }));
    await screen.findByRole("dialog", { name: "Applying" });
    expect(applies[0]?.fingerprint).toBe("feedfacefeedfacefeedfacefeedface");
    watch.push(watched(moved(planned(), { state: ChangeState.APPLIED })));
    const done = await screen.findByRole("dialog", { name: "nginx is deployed" });
    // Once it's up, the arrival's own button opens the app at its log.
    await user.click(within(done).getByRole("button", { name: "Open nginx" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/apps/svc_nginx/logs"));
  });

  it("comes back to the form when the first deploy fails, which Dockwell rolled back", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchChangeResponse>();
    const { sheet } = await openImage(
      api({
        changes: {
          proposeChange: () => ({ change: planned() }),
          watchChange: watch.stream,
          applyChange: () => ({ change: planned({ state: ChangeState.APPLYING }) }),
          discardChange: () => ({}),
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:doesnotexist");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await user.click(await screen.findByRole("button", { name: /Apply plan/ }));
    await screen.findByRole("dialog", { name: "Applying" });
    watch.push(
      watched(moved(planned(), { state: ChangeState.FAILED, error: "pull access denied", rolledBackBy: "chg_back" })),
    );
    const failed = await screen.findByRole("dialog", { name: "Couldn't create nginx" });
    expect(failed).toHaveTextContent("pull access denied");
    await user.click(within(failed).getByRole("button", { name: /Edit and try again/ }));
    const back = await screen.findByRole("dialog", { name: "New app" });
    const field = within(back).getByLabelText<HTMLInputElement>("Image");
    expect(field).toHaveValue("nginx:doesnotexist");
    // What went wrong is at the field, ready to change, not on a button.
    expect(field).toHaveAccessibleDescription("Pull access denied");
    await waitFor(() => {
      expect(field).toHaveFocus();
      expect(field.value.slice(field.selectionStart ?? 0, field.selectionEnd ?? 0)).toBe("nginx:doesnotexist");
    });
  });

  it("leaves what a failed check said, and what to do about it, as the server says it", async () => {
    const user = userEvent.setup();
    const said =
      "nginx runs, but fails its health check: GET /healthz on port 8080 answered 503 Service Unavailable. Fix what it answers, or the check, then try again.";
    const failed = moved(planned(), {
      state: ChangeState.FAILED,
      error: said,
      steps: [
        create(StepProgressSchema, {
          serverId: "srv_1",
          resourceId: "svc_nginx",
          state: StepState.FAILED,
          message: said,
          reason: "unhealthy",
        }),
      ],
    });
    const { sheet } = await openImage(
      api({
        changes: {
          proposeChange: () => ({ change: failed }),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: () => ({}),
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:sick");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    const plan = await screen.findByRole("dialog", { name: "Couldn't create nginx" });
    const notice = within(plan).getByRole("alert");
    expect(notice).toHaveTextContent("answered 503 Service Unavailable");
    expect(notice).toHaveTextContent("Fix what it answers, or the check, then try again.");
    expect(notice).not.toHaveTextContent("Check the image and its variables");
  });

  it("says what to check in what this form has, and lets you leave from the failure", async () => {
    const user = userEvent.setup();
    const failed = moved(planned(), {
      state: ChangeState.FAILED,
      error: "nginx stopped right after it started, with exit code 1. Check its command and variables, then try again.",
      steps: [
        create(StepProgressSchema, {
          serverId: "srv_1",
          resourceId: "svc_nginx",
          state: StepState.FAILED,
          message: "x",
          reason: "exits",
        }),
      ],
    });
    const { sheet, router } = await openImage(
      api({
        changes: {
          proposeChange: () => ({ change: failed }),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: () => ({}),
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:broken");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    const plan = await screen.findByRole("dialog", { name: "Couldn't create nginx" });
    const notice = within(plan).getByRole("alert");
    // This form has no command to check.
    expect(notice).toHaveTextContent("Check the image and its variables, then try again.");
    expect(notice).not.toHaveTextContent("command");
    await user.click(within(plan).getByRole("button", { name: /^Done/ }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/apps"));
  });

  it("keeps one shell and one scrim from the form to its plan and back, with your values and focus", async () => {
    const user = userEvent.setup();
    const { sheet } = await openImage(
      api({
        changes: {
          proposeChange: () => ({ change: planned() }),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: () => ({}),
        },
      }),
    );
    const scrim = document.querySelector(".dw-scrim");
    const image = within(sheet).getByLabelText("Image");
    await user.type(image, "nginx:1.27");
    await user.keyboard("{Control>}{Enter}{/Control}");
    const plan = await screen.findByRole("dialog", { name: "Review plan" });
    expect(plan).toBe(sheet);
    expect(document.querySelector(".dw-scrim")).toBe(scrim);
    expect(document.querySelectorAll(".dw-sheet")).toHaveLength(1);
    await user.click(within(plan).getByRole("button", { name: "Cancel" }));
    const back = await screen.findByRole("dialog", { name: "New app" });
    expect(back).toBe(sheet);
    expect(document.querySelector(".dw-scrim")).toBe(scrim);
    expect(within(back).getByLabelText("Image")).toHaveValue("nginx:1.27");
    expect(within(back).getByLabelText("Image")).toHaveFocus();
  });

  it("comes back to the form as you left it when you cancel the plan, and discards the plan", async () => {
    const user = userEvent.setup();
    const discard = vi.fn(() => ({}));
    const { sheet } = await openImage(
      api({
        changes: {
          proposeChange: () => ({ change: planned() }),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: discard,
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    const plan = await screen.findByRole("dialog", { name: "Review plan" });
    await user.click(within(plan).getByRole("button", { name: "Cancel" }));
    const back = await screen.findByRole("dialog", { name: "New app" });
    expect(within(back).getByLabelText("Image")).toHaveValue("nginx:1.27");
    await waitFor(() => expect(discard).toHaveBeenCalled());
  });

  it("asks before losing what you typed, and leaves at once when you typed nothing", async () => {
    const user = userEvent.setup();
    const { sheet, router } = await openImage(api());
    await user.type(within(sheet).getByLabelText("Image"), "nginx");
    await user.keyboard("{Escape}");
    expect(within(sheet).getByRole("status")).toHaveTextContent("Close, and lose what you typed here?");
    await user.click(within(sheet).getByRole("button", { name: "Keep editing" }));
    expect(within(sheet).getByLabelText("Image")).toHaveValue("nginx");
    await user.click(within(sheet).getByRole("button", { name: "Cancel" }));
    await user.click(within(sheet).getByRole("button", { name: "Discard" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/apps"));
  });

  it("goes on with Enter in a field", async () => {
    const user = userEvent.setup();
    const propose = vi.fn(() => ({ change: planned() }));
    const { sheet } = await openImage(
      api({
        changes: { proposeChange: propose, watchChange: feed<WatchChangeResponse>().stream, discardChange: () => ({}) },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27{Enter}");
    expect(await screen.findByRole("dialog", { name: "Review plan" })).toBeVisible();
    expect(propose).toHaveBeenCalledOnce();
  });

  it("says at the field what you can fix, before asking the API", async () => {
    const user = userEvent.setup();
    const propose = vi.fn();
    const { sheet } = await openImage(api({ changes: { proposeChange: propose } }));
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    expect(within(sheet).getByLabelText("Image")).toHaveAccessibleDescription(/Name the image to run/);
    await waitFor(() => expect(within(sheet).getByLabelText("Image")).toHaveFocus());

    await user.type(within(sheet).getByLabelText("Image"), "nginx");
    await user.type(within(sheet).getByPlaceholderText("nginx"), "Not A Name");
    await user.click(within(sheet).getByRole("button", { name: "Add port" }));
    await user.type(within(sheet).getByLabelText("On the server"), "99999");
    await user.click(within(sheet).getByRole("button", { name: "Add variable" }));
    await user.type(within(sheet).getAllByLabelText("Name")[1] as HTMLElement, "1BAD");
    await user.click(within(sheet).getByRole("button", { name: "Add volume" }));
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    expect(within(sheet).getByLabelText(/^Name/, { selector: "[placeholder=nginx]" })).toHaveAccessibleDescription(
      /lowercase letters/,
    );
    expect(within(sheet).getByLabelText("On the server")).toHaveAccessibleDescription("Use a port from 1 to 65535.");
    expect(within(sheet).getAllByLabelText("Name")[1]).toHaveAccessibleDescription(
      /Use letters, digits and underscores/,
    );
    expect(within(sheet).getByLabelText("Volume or server path")).toHaveAccessibleDescription(/Name a volume/);
    expect(propose).not.toHaveBeenCalled();
  });

  it("won't take the name of an app that runs here, which would change it", async () => {
    const user = userEvent.setup();
    const propose = vi.fn();
    const { sheet } = await openImage(
      api({
        services: {
          listServices: () => ({ services: [anApp("nginx", "nginx:1.26")] }),
          listServiceRevisions: () => ({}),
        },
        changes: { proposeChange: propose },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await waitFor(async () => {
      await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
      expect(within(sheet).getByPlaceholderText("nginx")).toHaveAccessibleDescription(
        /An app named nginx already runs here/,
      );
    });
    expect(propose).not.toHaveBeenCalled();
  });

  it("puts the API's refusal at the field it names, in plain language", async () => {
    const user = userEvent.setup();
    const { sheet } = await openImage(
      api({
        changes: {
          proposeChange: () => {
            const err = new ConnectError(
              "service agent in env_01M6M9 isn't valid: the server path / mounted at /host is the server's whole file system, so no container may mount it. Mount only the directory the container needs, such as /srv/app/data, or a volume",
              Code.InvalidArgument,
            );
            err.metadata.set("Dockwell-Error", "invalid");
            throw err;
          },
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await user.click(within(sheet).getByRole("button", { name: "Add volume" }));
    await user.type(within(sheet).getByLabelText("Volume or server path"), "/");
    await user.type(within(sheet).getByLabelText("Path in the app"), "/host");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    const path = within(sheet).getByLabelText("Volume or server path");
    await waitFor(() => expect(path).toHaveAccessibleDescription(/The server path \/ mounted at \/host/));
    expect(path).not.toHaveAccessibleDescription(/env_01M6M9/);
    await waitFor(() => expect(path).toHaveFocus());
    expect(screen.queryByRole("dialog", { name: "Review plan" })).not.toBeInTheDocument();
  });

  it("picks a volume's server folder from the server's own folders", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    const listed: string[] = [];
    const { sheet } = await openImage(
      api({
        files: {
          listFiles: (req) => {
            listed.push(`${req.serverId} ${req.path} ${req.lookup}`);
            const folder = (name: string) => ({ name, type: FileType.DIRECTORY });
            return req.path === "/"
              ? { path: "/", entries: [folder("srv"), folder("etc"), { name: "notes.txt", type: FileType.FILE }] }
              : { path: req.path, entries: [] };
          },
        },
        changes: {
          proposeChange: (req) => {
            proposals.push(req);
            throw new ConnectError("stop here", Code.FailedPrecondition);
          },
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await user.click(within(sheet).getByRole("button", { name: "Add volume" }));
    await user.click(within(sheet).getByRole("button", { name: "Pick a folder on the server" }));
    // The picker opens on the server's folders, as a lookup, by name, and a file isn't one.
    const folders = await within(sheet).findByRole("list", { name: "Folders in /" });
    expect(
      within(folders)
        .getAllByRole("button")
        .map((b) => b.textContent),
    ).toEqual(["etc", "srv"]);
    expect(listed[0]).toBe(`${SERVER} / true`);
    await user.click(within(folders).getByRole("button", { name: "srv" }));
    await user.type(within(sheet).getByLabelText("Path in the app"), "/data");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposals).toHaveLength(1));
    const edit = proposals[0]?.edits.find((e) => e.resource?.kind === "service");
    const service = edit?.spec?.kind.case === "service" ? edit.spec.kind.value : undefined;
    const mounts = service?.runs.case === "app" ? service.runs.value.mounts : [];
    expect(mounts[0]?.source).toEqual({ case: "hostPath", value: "/srv" });
    // And back to a volume, typed.
    await user.click(within(sheet).getByRole("button", { name: "Use a volume instead" }));
    expect(within(sheet).getByLabelText("Volume or server path")).toHaveValue("");
  });

  it("says above the form what is about none of its fields", async () => {
    const user = userEvent.setup();
    const { sheet } = await openImage(
      api({
        changes: {
          proposeChange: () => {
            throw new ConnectError(
              "hz-1 can't run service web now: Docker is installed, but isn't running. Start it with systemctl start docker",
              Code.FailedPrecondition,
            );
          },
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    expect(await within(sheet).findByRole("alert")).toHaveTextContent("Start it with systemctl start docker");
  });

  it("makes the plan with ports, variables, volumes, and an .env file pasted in", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    const { sheet } = await openImage(
      api({
        changes: {
          proposeChange: (req) => {
            proposals.push(req);
            return { change: planned() };
          },
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: () => ({}),
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await user.click(within(sheet).getByRole("button", { name: "Add port" }));
    // What the app listens on is the person's to say; the server's port starts at a free one.
    await user.type(within(sheet).getByLabelText("In the app"), "80");
    await waitFor(() => expect(within(sheet).getByLabelText<HTMLInputElement>("On the server").value).toBe("8080"));
    await user.click(within(sheet).getByRole("button", { name: "Add variable" }));
    within(sheet).getAllByLabelText("Name")[1]?.focus();
    await user.paste("A=1\nB=2");
    // Its fields are named once over the first row, and read out on every row.
    expect(sheet.querySelectorAll(".app-env label")).toHaveLength(2);
    expect(within(sheet).getAllByLabelText("Value")).toHaveLength(2);
    expect(
      within(sheet)
        .getAllByLabelText("Value")
        .map((v) => (v as HTMLInputElement).value),
    ).toEqual(["1", "2"]);
    await user.click(within(sheet).getByRole("button", { name: "Add volume" }));
    await user.type(within(sheet).getByLabelText("Volume or server path"), "site");
    await user.type(within(sheet).getByLabelText("Path in the app"), "/data");
    expect(within(sheet).getByText(/makes the volume/)).toBeVisible();
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    const edits = proposals[0]?.edits ?? [];
    expect(edits.map((e) => `${e.resource?.kind} ${e.resource?.name}`)).toEqual(["volume site", "service nginx"]);
    const app = edits[1]?.spec?.kind.case === "service" ? edits[1].spec.kind.value.runs.value : undefined;
    expect(app?.ports.map((p) => `${p.hostPort}:${p.containerPort}`)).toEqual(["8080:80"]);
  });

  it("says what a server path reaches at the field, and the plan asks a person for it", async () => {
    const user = userEvent.setup();
    const { sheet } = await openImage(
      api({
        changes: {
          proposeChange: () => ({
            change: planned({
              plan: create(ChangeSchema, {
                plan: {
                  fingerprint: "feedfacefeedfacefeedfacefeedface",
                  hostAccess: true,
                  summary: { create: 1 },
                  resources: [
                    {
                      id: "svc_agent",
                      resource: { kind: "service", name: "agent" },
                      action: PlanAction.CREATE,
                      hostAccess: [{ kind: HostAccessKind.DOCKER_SOCKET, path: "/var/run/docker.sock" }],
                    },
                  ],
                },
              }).plan,
            }),
          }),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: () => ({}),
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "portainer/portainer-ce:2");
    await user.click(within(sheet).getByRole("button", { name: "Add volume" }));
    const source = within(sheet).getByLabelText("Volume or server path");
    await user.type(source, "/srv/data");
    expect(within(sheet).getByText(/on the server\. You approve this in the plan; API tokens can't/)).toBeVisible();
    await user.clear(source);
    await user.type(source, "/var/run/docker.sock");
    expect(within(sheet).getByText(/control of Docker on the server, the same as root/)).toBeVisible();
    expect(within(sheet).getByText("You approve what it reaches in the plan")).toBeVisible();
    await user.type(within(sheet).getByLabelText("Path in the app"), "/var/run/docker.sock");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    const plan = await screen.findByRole("dialog", { name: "Review plan" });
    const risk = within(plan).getByRole("alert");
    expect(risk).toHaveTextContent(/gets root on/);
    expect(risk).toHaveTextContent("/var/run/docker.sock gives it control of Docker on the server, the same as root.");
    expect(within(plan).getByRole("button", { name: /Apply plan/ })).toBeDisabled();
    await user.type(within(plan).getByLabelText(/to apply it/), "feedface");
    expect(within(plan).getByRole("button", { name: /Apply plan/ })).toBeEnabled();
  });

  it("runs on the server with the most free memory from the second server on, which Change makes another, and asks in which environment once there is a choice", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    const { sheet } = await openImage(
      api(
        {
          resources: places("staging"),
          changes: {
            proposeChange: (req) => {
              proposals.push(req);
              return { change: planned() };
            },
            watchChange: feed<WatchChangeResponse>().stream,
            discardChange: () => ({}),
          },
        },
        hz1,
        aServer({ id: "srv_2", name: "hz-2" }),
      ),
    );
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    // Chosen at once, in one line (#792).
    expect(await within(runsOn).findByText("most free memory")).toBeVisible();
    expect(within(runsOn).getByText("hz-1")).toBeVisible();
    await user.selectOptions(await within(sheet).findByLabelText("Environment"), "env_staging");
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await user.click(within(runsOn).getByRole("button", { name: "Change where it runs" }));
    await user.click(within(runsOn).getByRole("checkbox", { name: "hz-1" }));
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    expect(within(sheet).getByText("Choose where it runs.")).toBeVisible();
    await user.click(within(runsOn).getByRole("checkbox", { name: "hz-2" }));
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(proposals[0]?.edits[0]?.servers).toEqual(["srv_2"]);
    expect(proposals[0]?.edits[0]?.resource?.scope).toBe("env_staging");
  });

  it("chooses the server with the most free memory, and an offline one can't be ticked, saying why", async () => {
    const user = userEvent.setup();
    const { sheet } = await openImage(
      api(
        {},
        aServer({ id: SERVER, name: "hz-1", stats: sample(10, 7) }),
        aServer({ id: "srv_2", name: "hz-2", stats: sample(10, 1) }),
        aServer({ id: "srv_3", name: "db-3", connection: Connection.UNREACHABLE, stats: sample(10, 0.1) }),
      ),
    );
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    expect(await within(runsOn).findByText("hz-2")).toBeVisible();
    expect(within(runsOn).getByText("most free memory")).toBeVisible();
    await user.click(within(runsOn).getByRole("button", { name: "Change where it runs" }));
    expect(within(runsOn).getByRole("checkbox", { name: /hz-2/ })).toBeChecked();
    expect(within(runsOn).getByRole("checkbox", { name: /db-3/ })).toBeDisabled();
    expect(runsOn).toHaveTextContent("Down, so it can't take a new app now");
  });

  it("chooses a healthy server before a degraded one with more free memory", async () => {
    const { sheet } = await openImage(
      api(
        {},
        aServer({ id: SERVER, name: "hz-1", stats: sample(10, 7) }),
        aServer({ id: "srv_2", name: "hz-2", stats: sample(10, 1), strainedSince: timestampFromDate(new Date()) }),
      ),
    );
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    expect(await within(runsOn).findByText("hz-1")).toBeVisible();
    expect(within(runsOn).queryByText("hz-2")).toBeNull();
  });

  it("fills a phone, with room for a thumb", async () => {
    onPhone();
    const { sheet, container } = await openImage(api());
    expect(sheet).toHaveClass("is-phone");
    await expectAccessible(document.body);
    await expectAccessible(container);
  });

  it("speaks Chinese", async () => {
    await activateLocale("zh-CN");
    renderAt("/apps/new?source=image", api());
    const sheet = await screen.findByRole("dialog", { name: "新建应用" });
    expect(within(sheet).getByRole("button", { name: "添加端口" })).toBeVisible();
    expect(within(sheet).getByLabelText("镜像")).toBeVisible();
  });
});

describe("New app, from a Compose file", () => {
  const web = anApp("web", "ghcr.io/acme/web:1", {
    ports: [{ hostPort: 8080, containerPort: 80 }],
    env: { API_KEY: "" },
    mounts: [{ source: { case: "hostPath", value: "/srv/conf" }, target: "/conf" }],
  });
  const compose = (more: Api["compose"]) => api({ compose: more ?? {} });

  it("says what a file makes as you type, then plans it and ends at the list", async () => {
    const user = userEvent.setup();
    const imports: ImportComposeRequest[] = [];
    const watch = feed<WatchChangeResponse>();
    const { router, container } = renderAt("/apps/new?source=compose", {
      ...compose({
        checkCompose: () =>
          create(CheckComposeResponseSchema, {
            services: [web, anApp("db", "postgres:17")],
            volumes: ["data"],
            networks: ["default"],
          }),
        importCompose: (req) => {
          imports.push(req);
          return { change: planned({ summary: "Run a Compose file" }) };
        },
      }),
      changes: {
        watchChange: watch.stream,
        applyChange: () => ({ change: planned({ state: ChangeState.APPLYING }) }),
        discardChange: () => ({}),
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    expect(within(sheet).getByRole("radio", { name: "Compose" })).toBeChecked();
    const review = within(sheet).getByRole("button", { name: "Review plan" });
    expect(review).toBeDisabled();
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("services:\n  web:\n    image: ghcr.io/acme/web:1\n");
    const preview = await within(sheet).findByRole("region", { name: "What this file makes" });
    expect(preview).toHaveTextContent("This makes 2 apps");
    expect(preview).toHaveTextContent("ghcr.io/acme/web:1");
    expect(preview).toHaveTextContent("8080:80");
    expect(preview).toHaveTextContent("Reaches /srv/conf");
    expect(preview).toHaveTextContent("data");
    expect(within(sheet).getByText("You approve what it reaches in the plan")).toBeVisible();
    await expectAccessible(document.body);
    await waitFor(() => expect(review).toBeEnabled());
    await user.click(review);
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(imports[0]?.summary).toBe("Run a Compose file");
    expect(imports[0]?.compose).toContain("ghcr.io/acme/web:1");
    expect(imports[0]?.environment).toBe("");
    expect(imports[0]?.servers).toEqual([]);
    await user.click(screen.getByRole("button", { name: /Apply plan/ }));
    await screen.findByRole("dialog", { name: "Applying" });
    watch.push(watched(moved(planned(), { state: ChangeState.APPLIED })));
    await user.click(await screen.findByRole("button", { name: "Show the apps" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/apps"));
    expect(container).toBeTruthy();
  });

  it("refuses at the line, by name, in plain language, and can't go on", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=compose",
      compose({
        checkCompose: () =>
          create(CheckComposeResponseSchema, {
            refusal: {
              message:
                "the service web uses `build`, and Dockwell can't build an image yet. Build and push the image, then name it with `image`",
              line: 3,
            },
          }),
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const field = within(sheet).getByLabelText("Compose file");
    await user.click(field);
    await user.paste("services:\n  web:\n    build: .\n");
    await waitFor(() => expect(field).toHaveAccessibleDescription(/^Line 3: the service web uses build/));
    expect(field).toHaveAttribute("aria-invalid", "true");
    expect(document.querySelector(".dw-code-mark")).toHaveStyle({ "--dw-code-line": "2" });
    // The file's own words are in mono.
    const words = [...sheet.querySelectorAll(".dw-field-error code")].map((c) => c.textContent);
    expect(words).toEqual(["build", "image"]);
    const review = within(sheet).getByRole("button", { name: "Review plan" });
    expect(review).toBeDisabled();
    // And the footer says why it can't go on.
    expect(within(sheet).getByText("Fix line 3 to review the plan")).toBeVisible();
    await expectAccessible(document.body);
  });

  it("says a file that isn't YAML at the line the parser gave up on, with no parser in it", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=compose",
      compose({
        checkCompose: () =>
          create(CheckComposeResponseSchema, {
            refusal: { message: "line 6: check the indentation, and that quotes and brackets close", line: 6 },
          }),
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const field = within(sheet).getByLabelText("Compose file");
    await user.click(field);
    await user.paste("services:\n  web:\n  image: [\n");
    await waitFor(() =>
      expect(field).toHaveAccessibleDescription("Line 6: check the indentation, and that quotes and brackets close."),
    );
    expect(document.querySelector(".dw-code-mark")).toHaveStyle({ "--dw-code-line": "5" });
  });

  it("says a file over the limit in plain words, without asking the API", async () => {
    const user = userEvent.setup();
    const check = vi.fn(() => create(CheckComposeResponseSchema, {}));
    renderAt("/apps/new?source=compose", compose({ checkCompose: check }));
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const field = within(sheet).getByLabelText("Compose file");
    await user.click(field);
    await user.paste(`# ${"x".repeat(300 << 10)}\nservices: {}\n`);
    await waitFor(() =>
      expect(field).toHaveAccessibleDescription(/^This file is 301 KiB, and Dockwell reads files of up to 256 KiB/),
    );
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();
    expect(within(sheet).getByText("This file is too large to read")).toBeVisible();
    await new Promise((r) => setTimeout(r, 400));
    expect(check).not.toHaveBeenCalled();
  });

  it("keeps the field to twelve lines, however long the file, so what comes next stays near", async () => {
    const user = userEvent.setup();
    const { container } = renderAt(
      "/apps/new?source=compose",
      compose({ checkCompose: () => create(CheckComposeResponseSchema, {}) }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const input = () => container.ownerDocument.querySelector<HTMLElement>(".dw-code-input");
    expect(input()).toHaveStyle({ "--dw-code-lines": "12" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("x\n".repeat(200));
    expect(input()).toHaveStyle({ "--dw-code-lines": "12" });
  });

  it("takes you to the variable it's waiting for, and hides what you type there until you ask", async () => {
    const user = userEvent.setup();
    const scrolled = vi.fn();
    Element.prototype.scrollIntoView = scrolled;
    renderAt(
      "/apps/new?source=compose",
      compose({
        checkCompose: () =>
          create(CheckComposeResponseSchema, {
            variables: [{ name: "DB_PASSWORD", required: true }],
            refusal: { message: "the Compose file uses DB_PASSWORD, with no value" },
          }),
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    // biome-ignore lint/suspicious/noTemplateCurlyInString: a Compose variable, as the file has it
    await user.paste("services:\n  a:\n    image: a:${DB_PASSWORD}\n");
    const go = await within(sheet).findByRole("button", { name: "Give DB_PASSWORD a value to review the plan" });
    await user.click(go);
    const field = within(sheet).getByLabelText(/DB_PASSWORD/);
    expect(scrolled).toHaveBeenCalled();
    expect(field).toHaveFocus();
    expect(field).toHaveAttribute("type", "password");
    const reveal = within(sheet).getByRole("button", { name: "Show the value" });
    expect(reveal).toHaveAttribute("aria-pressed", "false");
    await user.click(reveal);
    expect(field).toHaveAttribute("type", "text");
    expect(reveal).toHaveAttribute("aria-pressed", "true");
    await expectAccessible(document.body);
  });

  it("says what it would refuse before it asks for a secret", async () => {
    const user = userEvent.setup();
    renderAt(
      "/apps/new?source=compose",
      compose({
        checkCompose: () =>
          create(CheckComposeResponseSchema, {
            variables: [{ name: "DB_PASSWORD", required: true }],
            refusal: {
              message: "the service a has network_mode host, which Dockwell can't run yet",
              line: 4,
              endLine: 4,
            },
          }),
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    // biome-ignore lint/suspicious/noTemplateCurlyInString: a Compose variable, as the file has it
    await user.paste("services:\n  a:\n    image: a:${DB_PASSWORD}\n    network_mode: host\n");
    expect(await within(sheet).findByText(/Line 4: the service a has network_mode host/)).toBeVisible();
    expect(within(sheet).getByRole("button", { name: "Fix line 4 to review the plan" })).toBeVisible();
    expect(within(sheet).queryByRole("button", { name: /Give DB_PASSWORD/ })).not.toBeInTheDocument();
  });

  it("marks both lines when a parser can only say near which", async () => {
    const user = userEvent.setup();
    const { container } = renderAt(
      "/apps/new?source=compose",
      compose({
        checkCompose: () =>
          create(CheckComposeResponseSchema, {
            refusal: { message: "near lines 3\u20134: check for a missing colon on the first", line: 3, endLine: 4 },
          }),
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("services:\n  a:\n    image a\n    user: x\n");
    expect(await within(sheet).findByText(/Near lines 3\u20134: check for a missing colon on the first/)).toBeVisible();
    expect(container.ownerDocument.querySelector(".dw-code-mark")).toHaveStyle({
      "--dw-code-line": "2",
      "--dw-code-span": "2",
    });
  });

  it("names the project from the file, which you can change, and sends it", async () => {
    const user = userEvent.setup();
    const imports: ImportComposeRequest[] = [];
    renderAt("/apps/new?source=compose", {
      ...compose({
        checkCompose: () => create(CheckComposeResponseSchema, { name: "my_shop", services: [web] }),
        importCompose: (req) => {
          imports.push(req);
          return { change: planned() };
        },
      }),
      changes: { watchChange: feed<WatchChangeResponse>().stream, discardChange: () => ({}) },
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("name: my_shop\nservices:\n  web:\n    image: a\n");
    const name = within(sheet).getByLabelText(/^Project name/);
    // A name that wouldn't do is made into one that does.
    await waitFor(() => expect(name).toHaveValue("my-shop"));
    await waitFor(() => expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled());
    await user.clear(name);
    await user.type(name, "storefront");
    await waitFor(() => expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled());
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(imports[0]).toMatchObject({ project: "storefront", summary: "Run storefront from a Compose file" });
  });

  it("needs a name once other apps are here, as it could change what's there", async () => {
    const user = userEvent.setup();
    renderAt("/apps/new?source=compose", {
      ...compose({ checkCompose: () => create(CheckComposeResponseSchema, { services: [web] }) }),
      services: { listServices: () => ({ services: [anApp("old", "old:1")] }), listServiceRevisions: () => ({}) },
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("services:\n  web:\n    image: a\n");
    const review = within(sheet).getByRole("button", { name: "Review plan" });
    await within(sheet).findByRole("region", { name: "What this file makes" });
    await within(sheet).findByText("Name it to review the plan");
    expect(review).toBeDisabled();
    await user.type(within(sheet).getByLabelText(/^Project name/), "Not A Label");
    expect(within(sheet).getByLabelText(/^Project name/)).toHaveAccessibleDescription(/Use lowercase letters/);
    expect(review).toBeDisabled();
    await user.clear(within(sheet).getByLabelText(/^Project name/));
    await user.type(within(sheet).getByLabelText(/^Project name/), "shop");
    await waitFor(() => expect(review).toBeEnabled());
  });

  it("lets a file go in the default project with no name while that has no apps", async () => {
    const user = userEvent.setup();
    const imports: ImportComposeRequest[] = [];
    renderAt("/apps/new?source=compose", {
      ...compose({
        checkCompose: () => create(CheckComposeResponseSchema, { services: [web] }),
        importCompose: (req) => {
          imports.push(req);
          return { change: planned() };
        },
      }),
      changes: { watchChange: feed<WatchChangeResponse>().stream, discardChange: () => ({}) },
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("services:\n  web:\n    image: a\n");
    await waitFor(() => expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled());
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(imports[0]).toMatchObject({ project: "", summary: "Run a Compose file" });
  });

  it("puts the API's word that a file needs a project at the name", async () => {
    const user = userEvent.setup();
    renderAt("/apps/new?source=compose", {
      ...compose({
        checkCompose: () => create(CheckComposeResponseSchema, { services: [web] }),
        importCompose: () => {
          const err = new ConnectError("the Compose file names no project", Code.InvalidArgument);
          err.metadata.set("Dockwell-Error", "needs_project");
          throw err;
        },
      }),
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("services:\n  web:\n    image: a\n");
    await waitFor(() => expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled());
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() =>
      expect(within(sheet).getByLabelText(/^Project name/)).toHaveAccessibleDescription(
        /The Compose file names no project/,
      ),
    );
  });

  it("says why a file was refused as it planned, without the ID of where it would go", async () => {
    const user = userEvent.setup();
    renderAt("/apps/new?source=compose", {
      ...compose({
        checkCompose: () => create(CheckComposeResponseSchema, { services: [web] }),
        importCompose: () => {
          throw new ConnectError(
            "can't plan on hz-1: can't plan service web in env_01M6RD1VW6ECB3G1B1RVTCD8JD: the image a:1 isn't on this server",
            Code.FailedPrecondition,
          );
        },
      }),
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("services:\n  web:\n    image: a:1\n");
    await waitFor(() => expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled());
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await within(sheet).findByText(/the image a:1 isn't on this server/);
    expect(sheet).not.toHaveTextContent("env_");
  });

  it("starts past a name that's here already, and updates it only when you say so", async () => {
    const user = userEvent.setup();
    let asked = "";
    const { container } = renderAt("/apps/new?source=compose", {
      ...compose({
        checkCompose: () => create(CheckComposeResponseSchema, { name: "shop", services: [web] }),
        importCompose: (req) => {
          asked = req.project;
          throw new ConnectError("nothing more to do here", Code.FailedPrecondition);
        },
      }),
      resources: projectPlaces("shop"),
      services: {
        listServices: () => ({
          services: [
            anApp("front", "nginx:1.27", {}, { resource: { kind: "service", scope: "env_shop", name: "front" } }),
          ],
        }),
        listServiceRevisions: () => ({}),
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("name: shop\nservices:\n  web:\n    image: a\n");
    // A file's name a project has already, which may be chance, starts at the next free one.
    const field = within(sheet).getByRole("textbox", { name: /^Project name/ });
    await waitFor(() => expect(field).toHaveValue("shop-2"));
    expect(field).toHaveAccessibleDescription(/shop is here already · Update shop instead · Open shop.*Free/);
    expect(within(sheet).getByRole("link", { name: "Open shop" })).toHaveAttribute("href", "/apps/svc_front");
    await expectAccessible(container);
    // Updating what's there is a click away, and says so.
    await user.click(within(sheet).getByRole("button", { name: "Update shop instead" }));
    expect(field).toHaveValue("shop");
    expect(field).toHaveAccessibleDescription(
      /shop is here already: the plan updates it · Use shop-2 · Open shop.*Here already/,
    );
    await user.click(within(sheet).getByRole("button", { name: "Use shop-2" }));
    expect(field).toHaveValue("shop-2");
    await user.click(within(sheet).getByRole("button", { name: "Update shop instead" }));
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBe("shop"));
  });

  it("says a name that no project has is free, as it's typed", async () => {
    const user = userEvent.setup();
    renderAt("/apps/new?source=compose", {
      ...compose({ checkCompose: () => create(CheckComposeResponseSchema, { name: "blog", services: [web] }) }),
      resources: projectPlaces("shop"),
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("name: blog\nservices:\n  web:\n    image: a\n");
    const field = within(sheet).getByRole("textbox", { name: /^Project name/ });
    await waitFor(() => expect(field).toHaveValue("blog"));
    expect(field).toHaveAccessibleDescription(/Free/);
    expect(within(sheet).queryByRole("button", { name: /instead/ })).not.toBeInTheDocument();
  });

  it("says when a file writes a variable's value where anyone can read it, before there is a value", async () => {
    const user = userEvent.setup();
    renderAt("/apps/new?source=compose", {
      ...compose({
        checkCompose: () =>
          create(CheckComposeResponseSchema, {
            variables: [{ name: "REDIS_PASSWORD", required: true }],
            exposedVariables: [
              { name: "REDIS_PASSWORD", resource: { kind: "service", name: "shop" }, field: "command" },
              { name: "API_KEY", resource: { kind: "service", name: "shop" }, field: "command" },
              { name: "OWNER", resource: { kind: "service", name: "shop" }, field: "labels" },
              { name: "PREFIX", resource: { kind: "service", name: "shop" }, field: "environment" },
              { name: "MTU", resource: { kind: "network", name: "back" }, field: "driver_opts" },
            ],
            moreExposed: true,
            refusal: { message: "the Compose file uses REDIS_PASSWORD, with no value" },
          }),
      }),
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    // biome-ignore lint/suspicious/noTemplateCurlyInString: a Compose variable, as the file has it
    await user.paste('services:\n  shop:\n    image: a\n    command: ["${REDIS_PASSWORD}"]\n');
    // Two in one field say so once, and how to hide one depends on the field.
    const command = await within(sheet).findByText(/shop's command/);
    expect(command).toHaveTextContent(
      "Anyone who can read shop's command can see the value of REDIS_PASSWORD, API_KEY.",
    );
    expect(command).toHaveTextContent("Write the command as a list to keep it hidden.");
    const labels = within(sheet).getByText(/shop's labels/);
    expect(labels).toHaveTextContent("Don't pass a secret there.");
    const names = within(sheet).getByText(/shop's environment variable names/);
    expect(names).toHaveTextContent("Don't pass a secret there.");
    expect(within(sheet).getByText(/the network back's driver options/)).toHaveTextContent("MTU");
    expect(within(sheet).getByText(/more variables in plain sight/)).toBeVisible();
    // No false promise that a value isn't saved.
    expect(sheet).not.toHaveTextContent("aren't saved");
    await expectAccessible(document.body);
  });

  it("asks for what the file leaves out, rather than calling it wrong, and sends it", async () => {
    const user = userEvent.setup();
    const checks: Record<string, string>[] = [];
    renderAt(
      "/apps/new?source=compose",
      compose({
        checkCompose: (req) => {
          checks.push(req.variables);
          return req.variables["TAG"]
            ? create(CheckComposeResponseSchema, {
                variables: [{ name: "TAG", required: true }, { name: "HOST" }],
                services: [web],
              })
            : create(CheckComposeResponseSchema, {
                variables: [{ name: "TAG", required: true }, { name: "HOST" }],
                refusal: { message: "the Compose file uses TAG, with no value" },
              });
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    const field = within(sheet).getByLabelText("Compose file");
    await user.click(field);
    await user.paste("services:\n  web:\n    image: a:$TAG\n");
    const tag = await within(sheet).findByLabelText(/^TAG/);
    // It says which it needs.
    expect(within(sheet).getByText("Required")).toBeVisible();
    expect(within(sheet).getByText("Give TAG a value to review the plan")).toBeVisible();
    expect(field).not.toHaveAttribute("aria-invalid");
    // What has a default waits behind a button.
    expect(within(sheet).queryByLabelText(/HOST/)).not.toBeInTheDocument();
    await user.click(within(sheet).getByRole("button", { name: "1 with a default" }));
    expect(within(sheet).getByLabelText(/HOST/)).toBeVisible();
    await user.type(tag, "1.4");
    expect(await within(sheet).findByRole("region", { name: "What this file makes" })).toBeVisible();
    await waitFor(() => expect(checks.at(-1)).toEqual({ TAG: "1.4" }));
  });

  it("offers to remove what isn't in the file only when something isn't", async () => {
    const user = userEvent.setup();
    const imports: ImportComposeRequest[] = [];
    renderAt("/apps/new?source=compose", {
      ...compose({
        checkCompose: () => create(CheckComposeResponseSchema, { services: [web] }),
        importCompose: (req) => {
          imports.push(req);
          return { change: planned() };
        },
      }),
      services: {
        listServices: () => ({ services: [anApp("old", "old:1"), anApp("web", "x")] }),
        listServiceRevisions: () => ({}),
      },
      changes: { watchChange: feed<WatchChangeResponse>().stream, discardChange: () => ({}) },
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("services:\n  web:\n    image: a\n");
    // Into the project it would change, on purpose.
    await user.type(within(sheet).getByLabelText(/^Project name/), "default");
    const remove = await within(sheet).findByRole("switch", { name: /Remove what isn't in this file/ });
    // How many, and the names only when asked: there may be seventy.
    expect(sheet).toHaveTextContent("1 other app is here.");
    expect(within(sheet).queryByText("old")).not.toBeInTheDocument();
    await user.click(within(sheet).getByRole("button", { name: "Show it" }));
    expect(within(sheet).getByText("old")).toBeVisible();
    await user.click(remove);
    await waitFor(() => expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled());
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(imports[0]?.removeOrphans).toBe(true);
  });
});

describe("what a Compose file reads beside it", () => {
  const SECRET = "hunter2-not-for-the-page";
  const checking = (asked: { env: string; directory: string }[], refusal?: { message: string; line?: number }) => ({
    checkCompose: (req: { env: string; directory: string }) => {
      asked.push({ env: req.env, directory: req.directory });
      return create(CheckComposeResponseSchema, {
        ...(refusal && req.env !== "OK=1" && req.directory !== "/opt/shop" ? { refusal: { line: 0, ...refusal } } : {}),
        services: [anApp("db", "postgres:17")],
      });
    },
  });
  const typed = async (user: ReturnType<typeof userEvent.setup>, sheet: HTMLElement) => {
    await user.click(within(sheet).getByLabelText("Compose file"));
    await user.paste("services:\n  db:\n    image: postgres:17\n");
  };

  it("sends an .env and a directory to check and to plan, keeps neither, and hides the values", async () => {
    const user = userEvent.setup();
    const asked: { env: string; directory: string }[] = [];
    const imports: ImportComposeRequest[] = [];
    const set = vi.spyOn(Storage.prototype, "setItem");
    const { router } = renderAt("/apps/new?source=compose", {
      ...api({
        compose: {
          ...checking(asked),
          importCompose: (req) => {
            imports.push(req);
            return { change: planned({ summary: "Run a Compose file" }) };
          },
        },
      }),
      changes: { watchChange: feed<WatchChangeResponse>().stream, discardChange: () => ({}) },
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await typed(user, sheet);
    await user.click(within(sheet).getByRole("button", { name: "Add an .env file" }));
    const env = within(sheet).getByLabelText(".env file");
    expect(env.closest(".app-env-hidden")).not.toBeNull();
    await user.click(env);
    await user.paste(`POSTGRES_PASSWORD=${SECRET}`);
    await user.click(within(sheet).getByRole("button", { name: "Say which directory it's in" }));
    await user.type(within(sheet).getByLabelText(/Directory on the server/), "/opt/shop");
    await waitFor(() => expect(asked.at(-1)).toEqual({ env: `POSTGRES_PASSWORD=${SECRET}`, directory: "/opt/shop" }));
    // A person can check what they pasted.
    await user.click(within(sheet).getByRole("button", { name: "Show" }));
    expect(env.closest(".app-env-hidden")).toBeNull();
    const review = within(sheet).getByRole("button", { name: "Review plan" });
    await waitFor(() => expect(review).toBeEnabled());
    await user.click(review);
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(imports[0]?.env).toBe(`POSTGRES_PASSWORD=${SECRET}`);
    expect(imports[0]?.directory).toBe("/opt/shop");
    // Nowhere that outlives this sheet.
    expect(router.state.location.href).not.toContain(SECRET);
    expect(window.location.href).not.toContain(SECRET);
    for (const [, value] of set.mock.calls) expect(String(value)).not.toContain(SECRET);
    set.mockRestore();
  });

  it("puts what's wrong with an .env on the .env, at its line, and never its value", async () => {
    const user = userEvent.setup();
    const asked: { env: string; directory: string }[] = [];
    renderAt("/apps/new?source=compose", {
      ...api({
        compose: checking(asked, {
          message: "line 2 of the .env file has a $ before a name with no value. To write a $ of your own, use $$",
        }),
      }),
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await typed(user, sheet);
    await user.click(await within(sheet).findByLabelText(".env file"));
    await user.paste(`A=1\nB=${SECRET}$oops`);
    const env = within(sheet).getByLabelText(".env file");
    await waitFor(() => expect(env).toHaveAttribute("aria-invalid", "true"));
    expect(sheet).toHaveTextContent("Line 2 of the .env file has a $ before a name with no value.");
    // Only what was pasted holds it, and that is the field's own.
    const beyond = sheet.cloneNode(true) as HTMLElement;
    for (const field of beyond.querySelectorAll("textarea")) field.remove();
    expect(beyond).not.toHaveTextContent(SECRET);
    // It isn't the Compose file that's wrong.
    expect(within(sheet).getByLabelText("Compose file")).not.toHaveAttribute("aria-invalid", "true");
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();
    await waitFor(() => expect(sheet).toHaveTextContent("Fix the .env file to review the plan"));
  });

  it("opens the directory where a relative path needs it, and puts what's wrong there", async () => {
    const user = userEvent.setup();
    const asked: { env: string; directory: string }[] = [];
    renderAt("/apps/new?source=compose", {
      ...api({
        compose: checking(asked, {
          message:
            "the service db mounts ./data, a path relative to the Compose file, and Dockwell doesn't know where the file is on the server. Pass the directory it is in, as directory (--directory on the CLI), or use an absolute path, such as /srv/db/data, or a named volume",
          line: 4,
        }),
      }),
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await typed(user, sheet);
    const directory = await within(sheet).findByLabelText(/Directory on the server/);
    await waitFor(() => expect(directory).toHaveAttribute("aria-invalid", "true"));
    expect(within(sheet).getByLabelText("Compose file")).not.toHaveAttribute("aria-invalid", "true");
    await waitFor(() => expect(sheet).toHaveTextContent("Say where the file is to review the plan"));
    await user.type(directory, "/opt/shop");
    await waitFor(() => expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled());
  });

  it("puts a directory that won't do on the directory", async () => {
    const user = userEvent.setup();
    renderAt("/apps/new?source=compose", {
      ...api({
        compose: {
          checkCompose: (req) =>
            create(CheckComposeResponseSchema, {
              ...(req.directory === "opt/shop"
                ? {
                    refusal: {
                      message:
                        'the directory "opt/shop" isn\'t an absolute path, and a server has nowhere else to start from. Give the one the Compose file is in, such as /opt/shop',
                    },
                  }
                : {}),
              services: [anApp("db", "postgres:17")],
            }),
        },
      }),
    });
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    await typed(user, sheet);
    await user.click(await within(sheet).findByRole("button", { name: "Say which directory it's in" }));
    const directory = within(sheet).getByLabelText(/Directory on the server/);
    await user.type(directory, "opt/shop");
    await waitFor(() => expect(directory).toHaveAttribute("aria-invalid", "true"));
    expect(sheet).toHaveTextContent("isn't an absolute path");
  });
});

describe("New app, what it picks and what waits under Advanced", () => {
  const withHolder = (more: Api = {}) =>
    api({
      services: {
        listServices: () => ({
          services: [anApp("cache", "redis:7.4", { ports: [{ hostPort: 8080, containerPort: 6379 }] })],
        }),
        listServiceRevisions: () => ({}),
      },
      ...more,
    });

  it("takes a free port on the server, and says what holds one that's typed", async () => {
    const user = userEvent.setup();
    const { sheet } = await openImage(withHolder());
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await user.click(within(sheet).getByRole("button", { name: "Add port" }));
    await user.type(within(sheet).getByLabelText("In the app"), "80");
    const host = within(sheet).getByLabelText<HTMLInputElement>("On the server");
    // cache publishes 8080, so the first free port is 8081.
    await waitFor(() => expect(host.value).toBe("8081"));
    expect(host).toHaveAccessibleDescription(/Free/);
    await user.clear(host);
    await user.type(host, "8080");
    expect(host).toHaveAttribute("aria-invalid", "true");
    expect(sheet).toHaveTextContent("cache uses it · Use 8081");
    await user.click(within(sheet).getByRole("button", { name: "Use 8081" }));
    expect(host.value).toBe("8081");

    // A second port doesn't take the first one's.
    await user.click(within(sheet).getByRole("button", { name: "Add port" }));
    const second = within(sheet).getAllByLabelText<HTMLInputElement>("On the server")[1];
    expect(second?.value).toBe("8082");
  });

  it("leaves a port someone types alone when the free one lands as they type", async () => {
    const user = userEvent.setup();
    // What runs on the server comes back only when told to, as on a slow server.
    let answer = () => {};
    const read = new Promise<void>((resolve) => (answer = resolve));
    const { sheet } = await openImage(
      withHolder({
        services: {
          listServices: async () => {
            await read;
            return {
              services: [anApp("cache", "redis:7.4", { ports: [{ hostPort: 8080, containerPort: 6379 }] })],
            };
          },
          listServiceRevisions: () => ({}),
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    await user.click(within(sheet).getByRole("button", { name: "Add port" }));
    await user.type(within(sheet).getAllByLabelText("In the app")[0] as HTMLElement, "80");
    await user.click(within(sheet).getByRole("button", { name: "Add port" }));
    await user.type(within(sheet).getAllByLabelText("In the app")[1] as HTMLElement, "3000");
    const [first, second] = within(sheet).getAllByLabelText<HTMLInputElement>("On the server");
    if (!first || !second) throw new Error("two port rows");
    // Into the first while it's still empty; the free ports land before the first key.
    await user.click(first);
    answer();
    await waitFor(() => expect(second.value).toBe("3000"));
    expect(first.value).toBe("");
    await user.type(first, "94");
    await user.type(first, "11");
    expect(first.value).toBe("9411");
    expect(first).not.toHaveAttribute("aria-invalid", "true");
  });

  it("starts the rest at defaults it names, and plans what's changed, with the command that does the same", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
    const { sheet } = await openImage(
      withHolder({
        changes: {
          proposeChange: (req) => {
            proposals.push(req);
            return { change: planned() };
          },
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: () => ({}),
        },
      }),
    );
    await user.type(within(sheet).getByLabelText("Image"), "nginx:1.27");
    const advanced = within(sheet).getByRole("button", { name: "Advanced" });
    expect(advanced).toHaveAccessibleDescription(
      "The image's command · Restarts unless stopped · No limits · No health check",
    );
    await user.click(within(sheet).getByRole("button", { name: "Add port" }));
    await user.type(within(sheet).getByLabelText("In the app"), "80");
    await user.click(advanced);
    await user.type(within(sheet).getByLabelText("Memory limit"), "512");
    await user.type(within(sheet).getByLabelText("Health check path"), "/healthz");
    await user.selectOptions(within(sheet).getByLabelText("Restarts"), String(RestartPolicy.ON_FAILURE));

    // An amount that isn't one is said at its field, with Advanced open.
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    expect(within(sheet).getByLabelText("Memory limit")).toHaveAccessibleDescription(/Use an amount from 6M/);
    expect(proposals).toEqual([]);
    // The refused field has focus, its text selected to type over.
    await waitFor(() => expect(within(sheet).getByLabelText("Memory limit")).toHaveFocus());
    await user.clear(within(sheet).getByLabelText("Memory limit"));
    await user.type(within(sheet).getByLabelText("Memory limit"), "512M");

    await user.click(within(sheet).getByRole("button", { name: "Copy as CLI command" }));
    expect(writeText).toHaveBeenCalledWith(
      `dockwell services create nginx --app-image nginx:1.27 --app-ports '{"hostPort":8081,"containerPort":80,"protocol":"PROTOCOL_TCP"}' --app-restart on-failure --app-healthcheck-http-port 80 --app-healthcheck-http-path /healthz --app-resources-memory 512M`,
    );

    // Closed again, it says what was changed.
    await user.click(within(sheet).getByRole("button", { name: /^Advanced/ }));
    expect(within(sheet).getByText("3 changed")).toBeVisible();

    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    const edit = proposals[0]?.edits[0];
    const app = edit?.spec?.kind.case === "service" ? edit.spec.kind.value.runs.value : undefined;
    expect(app).toMatchObject({
      restart: RestartPolicy.ON_FAILURE,
      resources: { memory: "512M", cpus: "" },
      healthcheck: { http: { port: 80, path: "/healthz" } },
    });
    expect(app?.command).toEqual([]);
  });

  it("takes variables from an .env file, in place of any of the same name", async () => {
    const user = userEvent.setup();
    const { sheet } = await openImage(api());
    await user.click(within(sheet).getByRole("button", { name: "Add variable" }));
    await user.type(within(sheet).getByLabelText("Name"), "A");
    await user.upload(
      sheet.querySelector<HTMLInputElement>('.app-section input[type="file"]') as HTMLInputElement,
      new File(["# comment\nA=one\nexport B='two'\n"], ".env", { type: "text/plain" }),
    );
    await waitFor(() => expect(within(sheet).getAllByLabelText("Value")).toHaveLength(2));
    expect(
      within(sheet)
        .getAllByLabelText<HTMLInputElement>(/^Name$/)
        .map((n) => n.value),
    ).toEqual(["A", "B"]);
    expect(
      within(sheet)
        .getAllByLabelText<HTMLInputElement>("Value")
        .map((v) => v.value),
    ).toEqual(["one", "two"]);
  });
});

describe("New app, its image picked and read", () => {
  const images = {
    searchImages: (req: { term: string }) =>
      req.term.startsWith("ngi")
        ? {
            answer: ImageAnswer.FOUND,
            matches: [{ name: "nginx", description: "Official build of Nginx.", official: true }],
          }
        : { answer: ImageAnswer.FOUND },
    listImageTags: () => ({
      answer: ImageAnswer.FOUND,
      tags: [
        { name: "1.28", digest: "sha256:28", latest: true },
        { name: "latest", digest: "sha256:28", latest: true },
        { name: "1.27", digest: "sha256:27" },
      ],
    }),
    getImage: (req: { reference: string }) =>
      req.reference.startsWith("nginx:1.2")
        ? {
            answer: ImageAnswer.FOUND,
            digest: "sha256:28",
            config: {
              ports: [{ port: 80 }],
              env: [
                { name: "NGINX_VERSION", value: "1.28.0" },
                { name: "NGINX_ENTRYPOINT_QUIET_LOGS", value: "" },
              ],
              volumes: ["/usr/share/nginx/html"],
            },
          }
        : { answer: ImageAnswer.NOT_FOUND },
  };

  it("searches, lists a name's versions newest first, says it's there, and fills in what it declares", async () => {
    const user = userEvent.setup();
    const { sheet } = await openImage(api({ images }));
    const field = within(sheet).getByRole("combobox", { name: "Image" });
    await user.type(field, "ngi");
    const found = await within(sheet).findByRole("option", { name: /nginx/ });
    expect(found).toHaveTextContent("Official");
    await user.click(found);
    expect(field).toHaveValue("nginx:");
    const versions = await within(sheet).findAllByRole("option");
    expect(versions.map((o) => o.textContent)).toEqual(["1.28latest", "latest", "1.27"]);
    await user.click(versions[0] as HTMLElement);
    expect(field).toHaveValue("nginx:1.28");
    await waitFor(() => expect(field).toHaveAccessibleDescription(/Found/));
    await expectAccessible(document.body);

    // Nobody typed a port: the image said 80, and a free one on the server takes it.
    expect(within(sheet).getByLabelText<HTMLInputElement>("In the app").value).toBe("80");
    await waitFor(() => expect(within(sheet).getByLabelText<HTMLInputElement>("On the server").value).toBe("8080"));
    expect(within(sheet).getByLabelText<HTMLInputElement>("Path in the app").value).toBe("/usr/share/nginx/html");
    expect(within(sheet).getByLabelText<HTMLInputElement>("Volume or server path").value).toBe("nginx-html");
    // What it sets for itself, such as its version, isn't offered; what it lets you set is, as it gives it.
    expect(
      within(sheet)
        .getAllByLabelText<HTMLInputElement>(/^Name$/)
        .map((n) => n.value),
    ).toEqual(["NGINX_ENTRYPOINT_QUIET_LOGS"]);

    // Typing stays possible, and says what the registry says.
    await user.clear(field);
    await user.type(field, "acme/missing:1");
    await waitFor(() => expect(field).toHaveAccessibleDescription(/Not found, or private/));
  });
});

describe("New app, from the catalog (#617)", () => {
  const ghost = create(EntrySchema, {
    id: "ghost",
    name: "Ghost",
    summary: "A blog",
    category: "cms",
    version: "6.0.0",
  });
  const memos = create(EntrySchema, {
    id: "memos",
    name: "Memos",
    summary: "Short notes",
    category: "notes",
    version: "1.0",
  });
  const wordpress = create(EntrySchema, {
    id: "wordpress",
    name: "WordPress",
    summary: "Websites",
    category: "cms",
    version: "7.1",
  });
  const catalogApi = (more: Api["catalog"] = {}): Api =>
    api({
      catalog: {
        listCatalogEntries: catalogPages([ghost, memos, wordpress]),
        getCatalogEntry: (req) => {
          const entry = [ghost, memos, wordpress].find((e) => e.id === req.id) ?? ghost;
          return {
            entry,
            project: entry.id,
            values: {},
            parts: [{ service: entry.id, image: `${entry.id}:1`, opens: true }],
          };
        },
        ...more,
      },
    });

  it("opens on the catalog, the apps most people start with first, and finds others as you type", async () => {
    const user = userEvent.setup();
    const { container, router } = renderAt("/apps/new", catalogApi());
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    expect(within(sheet).getByRole("radio", { name: "Catalog" })).toBeChecked();
    const search = within(sheet).getByRole("textbox", { name: "Search the catalog" });
    expect(search).toHaveFocus();
    const results = await within(sheet).findByRole("region", { name: "Featured" });
    expect(
      within(results)
        .getAllByRole("button")
        .map((b) => b.querySelector(".new-app-entry-name")?.textContent),
    ).toEqual(["WordPress", "Ghost", "Memos"]);
    await expectAccessible(container);
    await user.type(search, "notes");
    await waitFor(() => expect(router.state.location.search).toEqual({ q: "notes" }));
    const found = await within(sheet).findByRole("region", { name: "1 app" });
    expect(within(found).getByRole("button", { name: /Memos/ })).toBeVisible();
    // Image, Compose, Git and a folder stay a step away, in the same sheet.
    await user.click(within(sheet).getByRole("radio", { name: "Image" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ source: "image" }));
    expect(screen.getByRole("dialog", { name: "New app" })).toBe(sheet);
    expect(within(sheet).getByLabelText("Image")).toBeVisible();
  });

  it("turns into the app's install form when one is picked, comes back to the words on Back, and installs with a plan", async () => {
    const user = userEvent.setup();
    const asked: InstallCatalogEntryRequest[] = [];
    const { router } = renderAt(
      "/apps/new?q=blog",
      catalogApi({
        installCatalogEntry: (req) => {
          asked.push(req);
          throw new ConnectError("stop here", Code.FailedPrecondition);
        },
      }),
    );
    let sheet = await screen.findByRole("dialog", { name: "New app" });
    await user.click(await within(sheet).findByRole("button", { name: /Ghost/ }));
    const install = await screen.findByRole("dialog", { name: "Install Ghost" });
    expect(router.state.location.search).toEqual({ q: "blog", entry: "ghost" });
    await user.click(within(install).getByRole("button", { name: "Back" }));
    sheet = await screen.findByRole("dialog", { name: "New app" });
    expect(within(sheet).getByRole("textbox", { name: "Search the catalog" })).toHaveValue("blog");
    await user.click(await within(sheet).findByRole("button", { name: /Ghost/ }));
    const again = await screen.findByRole("dialog", { name: "Install Ghost" });
    await user.click(await within(again).findByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked.map((r) => r.id)).toEqual(["ghost"]));
  });

  it("offers an image when nothing in the catalog has the words", async () => {
    const user = userEvent.setup();
    const { router } = renderAt("/apps/new?q=zzz", catalogApi());
    const sheet = await screen.findByRole("dialog", { name: "New app" });
    expect(await within(sheet).findByRole("heading", { name: "No app matches" })).toBeVisible();
    await user.click(within(sheet).getByRole("button", { name: "Run an image" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ source: "image" }));
  });
});
