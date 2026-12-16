// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  type ApprovePreviewRequest,
  PreviewPolicySchema,
  PreviewSchema,
  PreviewSelection,
  PreviewState,
  StepUpAction,
  StepUpNeededSchema,
} from "@dockwell/api";
import { cleanup, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { anApp, aRevision, ENV, places, running, SERVER } from "../../test/apps";
import { requestOptions, stubPasskeys } from "../../test/auth";
import { type Api, onPhone, renderAt } from "../../test/render";
import { aServer } from "../../test/servers";

const hz1 = aServer({ id: SERVER, name: "hz-1", inventory: { addresses: ["49.12.33.7"] } });
const web = anApp("web", "ghcr.io/acme/web:1.5");

function baseApi(extra: Api = {}): Api {
  return {
    servers: { listServers: () => ({ servers: [hz1] }) },
    resources: places(),
    services: {
      listServices: () => ({ services: [web] }),
      listServiceRevisions: () => ({ revisions: [aRevision(1n, "ghcr.io/acme/web:1.5")] }),
    },
    containers: { listContainers: () => ({ containers: [] }) },
    health: running(web),
    changes: { listChanges: () => ({ changes: [] }) },
    ...extra,
  };
}

const enabledPolicy = create(PreviewPolicySchema, {
  enabled: true,
  seed: true,
  server: SERVER,
  zone: "preview.example.com",
  maxPreviews: 5,
  ttlDays: 7,
  repositoryId: 42n,
  repositoryName: "acme/web",
  selection: PreviewSelection.LABEL,
  label: "preview",
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("App · Previews tab (ADR 0139)", () => {
  it("explains how to enable previews when no policy or previews exist", async () => {
    const { container } = renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({ previews: [] }),
        },
      }),
    );

    expect(await screen.findByText("Previews aren't enabled for this environment")).toBeVisible();
    expect(screen.getByRole("button", { name: "Set up preview rules" })).toBeVisible();
    await expectAccessible(container);
  });

  it("shows waiting same-repo PR, approves one exact commit from the sheet with seed and shared values off by default", async () => {
    const user = userEvent.setup();
    const approveCalls: ApprovePreviewRequest[] = [];
    const sha = "1234567890abcdef1234567890abcdef12345678";

    const waiting = create(PreviewSchema, {
      id: "pvw_same_repo",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr42",
      environmentName: "staging-pr-42-g1",
      branch: "feat/checkout",
      generation: 1,
      state: PreviewState.WAITING,
      pullRequest: 42,
      pullRequestTitle: "Add express checkout",
      pullRequestAuthor: "octocat",
      headCommit: sha,
      headPushedBy: "octocat",
      fork: false,
      changedFiles: ["src/checkout.ts", "Dockerfile"],
      waitingReasonCode: "needs_approval",
      waitingReason: "Waiting for approval of commit 1234567.",
      capabilities: ["deploy"],
      createdAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
    });

    const { container } = renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({
            previews: [waiting],
            policy: enabledPolicy,
            activeCount: 1,
          }),
          approvePreview: (req) => {
            approveCalls.push(req);
            return { preview: create(PreviewSchema, { ...waiting, state: PreviewState.DEPLOYING }) };
          },
        },
      }),
    );

    expect(await screen.findByRole("heading", { name: /#42 Add express checkout/ })).toBeVisible();
    expect(screen.getByText("Waiting for approval")).toBeVisible();
    expect(screen.getByText("1 open · 0 awake · 4 of 5 slots free")).toBeVisible();
    expect(screen.getByText("Preview rules")).toBeVisible();
    expect(screen.getByText("acme/web")).toBeVisible();

    await user.click(screen.getByRole("button", { name: "Approve" }));

    const sheet = await screen.findByRole("dialog", { name: "Approve pull request #42" });
    expect(within(sheet).getByText(sha)).toBeVisible();
    expect(within(sheet).getByText("src/checkout.ts")).toBeVisible();
    expect(within(sheet).getByText("Dockerfile")).toBeVisible();
    // Deploy is on; Shared values is available (off by default) for same-repo PRs and so is Database seed.
    expect(within(sheet).getByRole("switch", { name: "Deploy" })).toBeChecked();
    expect(within(sheet).getByRole("switch", { name: "Shared values" })).not.toBeChecked();
    expect(within(sheet).getByRole("switch", { name: "Database seed" })).not.toBeChecked();
    expect(within(sheet).queryByText("Not yet available.")).not.toBeInTheDocument();

    await expectAccessible(container);

    await user.click(within(sheet).getByRole("button", { name: "Approve" }));
    expect(approveCalls).toHaveLength(1);
    expect(approveCalls[0]?.id).toBe("pvw_same_repo");
    expect(approveCalls[0]?.commit).toBe(sha);
    expect(approveCalls[0]?.capabilities).toEqual(["deploy"]);
  });

  it("shows why a preview cannot sleep or wake and opens rules for an editor", async () => {
    const user = userEvent.setup();
    const previews = ["over_budget", "manual_stop", "health_failed", "interrupted", "recovery_pending"].map(
      (sleepReason, i) =>
        create(PreviewSchema, {
          id: `pvw_${i}`,
          branch: `branch-${i}`,
          projectId: "prj_1",
          sourceEnvironmentId: ENV,
          state: i === 1 ? PreviewState.WAITING : PreviewState.ACTIVE,
          asleep: i > 0,
          sleepReason,
          sleepRequiredBytes: 1610612736n,
          sleepAllocationGib: 1,
        }),
    );
    renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({
            previews,
            sourceEnvironmentId: ENV,
            sourceEnvironmentName: "staging",
            policy: enabledPolicy,
            activeCount: 3,
          }),
        },
      }),
    );
    expect(await screen.findByText("Won't sleep: needs 1.5 GiB, allocation is 1 GiB")).toBeVisible();
    expect(screen.getByText("Stopped by a person. Choose Wake to start the containers")).toBeVisible();
    expect(screen.getByText("Asleep. Health checks failed during wake")).toBeVisible();
    expect(screen.getByText("Wake interrupted. The next request will try again")).toBeVisible();
    expect(screen.getByText("Asleep. The agent is restoring preview state")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Edit rules" }));
    expect(await screen.findByRole("dialog", { name: "Preview rules" })).toBeVisible();
  });

  it.each([0, 42])("offers redeploy after a crash, keeping PR approval for #%i", async (pullRequest) => {
    const user = userEvent.setup();
    const redeploy = vi.fn(() => ({}));
    const preview = create(PreviewSchema, {
      id: "pvw_crash",
      branch: "fix",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      state: PreviewState.ACTIVE,
      asleep: true,
      sleepReason: "crashed",
      sleepExitCode: 17,
      pullRequest,
      commit: "1234567890abcdef1234567890abcdef12345678",
    });
    renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({ previews: [preview], policy: enabledPolicy, activeCount: 1 }),
          redeployPreview: redeploy,
        },
      }),
    );
    expect(await screen.findByText("Crashed")).toBeVisible();
    expect(screen.getByText("Exit code 17")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Redeploy" }));
    if (pullRequest) {
      expect(await screen.findByRole("dialog")).toBeVisible();
      expect(redeploy).not.toHaveBeenCalled();
    } else {
      expect(redeploy).toHaveBeenCalledOnce();
    }
  });

  it("requires confirmation before starting person-stopped containers on a waiting preview", async () => {
    const user = userEvent.setup();
    const calls: boolean[] = [];
    const preview = create(PreviewSchema, {
      id: "pvw_42",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      branch: "checkout",
      pullRequest: 42,
      state: PreviewState.WAITING,
      waitingReasonCode: "deploy_failed",
      asleep: true,
      sleepReason: "manual_stop",
    });
    renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({ previews: [preview], policy: enabledPolicy }),
          wakePreview: (req) => {
            calls.push(req.startStopped);
            preview.asleep = false;
            preview.sleepReason = "";
            return { preview };
          },
        },
      }),
    );
    const open = async () => {
      await user.click(await screen.findByRole("button", { name: "More actions for pull request 42" }));
      await user.click(await screen.findByRole("menuitem", { name: "Wake" }));
      return screen.findByRole("dialog", { name: "Start containers a person stopped?" });
    };
    await user.click(within(await open()).getByRole("button", { name: "Cancel" }));
    expect(calls).toEqual([]);
    await user.click(within(await open()).getByRole("button", { name: "Start containers" }));
    expect(calls).toEqual([true]);
  });

  it("sleeps and wakes from the menu, keeping the preview slot and URL", async () => {
    const user = userEvent.setup();
    const calls: string[] = [];
    const preview = create(PreviewSchema, {
      id: "pvw_42",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr42",
      environmentName: "pr42",
      branch: "checkout",
      generation: 1,
      state: PreviewState.ACTIVE,
      pullRequest: 42,
      pullRequestTitle: "Checkout",
      urls: ["https://checkout.preview.example.com"],
      sleepsAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
    });
    const { container } = renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({ previews: [preview], policy: enabledPolicy, activeCount: 1 }),
          sleepPreview: (req) => {
            calls.push(`sleep ${req.id}`);
            preview.asleep = true;
            return { preview };
          },
          wakePreview: (req) => {
            expect(req.startStopped).toBe(false);
            calls.push(`wake ${req.id}`);
            preview.asleep = false;
            return { preview };
          },
        },
      }),
    );
    expect(await screen.findByText(/Awake, sleeps at/)).toBeVisible();
    expect(screen.getByText("1 open · 1 awake · 4 of 5 slots free")).toBeVisible();
    const actions = screen.getByRole("button", { name: "More actions for pull request 42" });
    await user.click(actions);
    await user.click(await screen.findByRole("menuitem", { name: "Sleep" }));
    expect(await screen.findByText("Asleep, wakes on request")).toBeVisible();
    expect(screen.getByText("1 open · 0 awake · 4 of 5 slots free")).toBeVisible();
    expect(screen.getByRole("link", { name: "Open" })).toHaveAttribute("href", preview.urls[0]);
    await expectAccessible(container);
    await user.click(actions);
    await user.click(await screen.findByRole("menuitem", { name: "Wake" }));
    expect(await screen.findByText(/Awake, sleeps at/)).toBeVisible();
    expect(calls).toEqual(["sleep pvw_42", "wake pvw_42"]);
  });

  it("hides shared-values and seed for fork PRs and completes passkey step-up before approving", async () => {
    const user = userEvent.setup();
    const passkeys = stubPasskeys();
    const sha = "abcdef1234567890abcdef1234567890abcdef12";
    let attempts = 0;
    let receivedProofToken = "";

    const forkPR = create(PreviewSchema, {
      id: "pvw_fork",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr99",
      environmentName: "staging-pr-99-g1",
      branch: "contrib/fix-docs",
      generation: 1,
      state: PreviewState.WAITING,
      pullRequest: 99,
      pullRequestTitle: "Fix typo from fork",
      pullRequestAuthor: "outsider",
      headCommit: sha,
      headPushedBy: "outsider",
      fork: true,
      changedFiles: ["README.md"],
      waitingReasonCode: "fork_needs_passkey",
      waitingReason: "Fork pull request: passkey approval is required for commit abcdef1.",
      capabilities: ["deploy"],
      createdAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
    });

    renderAt(
      "/apps/svc_web/previews",
      baseApi({
        auth: {
          beginStepUp: () => ({
            ceremonyId: "chl_fork",
            optionsJson: requestOptions,
          }),
          finishStepUp: () => ({ proof: "proof_fork_token" }),
        },
        previews: {
          listPreviews: () => ({
            previews: [forkPR],
            policy: enabledPolicy,
            activeCount: 1,
          }),
          approvePreview: (req) => {
            attempts++;
            if (!req.proof) {
              throw new ConnectError(
                "Fork approval needs a passkey",
                Code.PermissionDenied,
                new Headers({ "Dockwell-Error": "needs_step_up" }),
                [
                  {
                    desc: StepUpNeededSchema,
                    value: { action: StepUpAction.APPROVE_FORK_PREVIEW, target: `pvw_fork:${sha}` },
                  },
                ],
              );
            }
            receivedProofToken = req.proof;
            return { preview: create(PreviewSchema, { ...forkPR, state: PreviewState.DEPLOYING }) };
          },
        },
      }),
    );

    expect(await screen.findByRole("heading", { name: /#99 Fix typo from fork/ })).toBeVisible();
    expect(screen.getByText("Fork")).toBeVisible();

    await user.click(screen.getByRole("button", { name: "Approve" }));
    const sheet = await screen.findByRole("dialog", { name: "Approve pull request #99" });

    // Fork approval sheet must omit Shared values and Database seed.
    expect(within(sheet).queryByText("Shared values")).not.toBeInTheDocument();
    expect(within(sheet).queryByText("Database seed")).not.toBeInTheDocument();
    expect(within(sheet).getByText("Every fork commit needs a passkey before it deploys.")).toBeVisible();

    await user.click(within(sheet).getByRole("button", { name: "Approve with passkey" }));

    expect(passkeys.get).toHaveBeenCalledTimes(1);
    expect(attempts).toBe(2);
    expect(receivedProofToken).toBe("proof_fork_token");
  });

  it("shows active preview, revoke/close actions, editor warning, missing GitHub permission, and recently closed tombstones on phone too", async () => {
    onPhone();
    const user = userEvent.setup();
    const revokeCalls: string[] = [];
    const active = create(PreviewSchema, {
      id: "pvw_live",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr7",
      sourceEnvironmentName: "staging",
      seed: [
        { service: "orders", backupId: "bkp_verified", takenAt: timestampFromDate(new Date(Date.now() - 60000)) },
        { service: "catalog", emptyReason: "update_agent" },
        { service: "users", emptyReason: "login_verification_failed" },
        { service: "users", emptyReason: "external_database" },
        { service: "warehouse", pending: true },
        { service: "mysql", emptyReason: "unsafe_setting:--skip-grant-tables" },
      ],
      environmentName: "staging-pr-7-g1",
      branch: "feat/live",
      commit: "1111111111111111111111111111111111111111",
      headCommit: "1111111111111111111111111111111111111111",
      authorizedCommit: "1111111111111111111111111111111111111111",
      authorizedBy: "mira",
      generation: 1,
      state: PreviewState.ACTIVE,
      pullRequest: 7,
      pullRequestTitle: "Live preview",
      pullRequestAuthor: "mira",
      urls: ["https://web.staging-pr-7-g1.preview.example.com"],
      capabilities: ["deploy"],
      createdAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
    });
    const closed = create(PreviewSchema, {
      id: "pvw_old",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr5",
      environmentName: "staging-pr-5-g1",
      branch: "fix/old",
      generation: 1,
      state: PreviewState.CLOSED,
      pullRequest: 5,
      pullRequestTitle: "Old merged PR",
      closeReason: "merged",
      closedAt: timestampFromDate(new Date("2026-12-14T12:00:00Z")),
    });

    const { container } = renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({
            previews: [active, closed],
            policy: enabledPolicy,
            activeCount: 1,
            pullRequestsPermissionMissing: true,
            permissionsUrl: "https://github.com/organizations/acme/settings/installations/1",
          }),
          revokePreviewAuthorization: (req) => {
            revokeCalls.push(req.id);
            return {};
          },
        },
      }),
    );

    expect(await screen.findByText("Pull request previews need GitHub permission")).toBeVisible();
    expect(screen.getByRole("link", { name: "Update permissions on GitHub" })).toHaveAttribute(
      "href",
      "https://github.com/organizations/acme/settings/installations/1",
    );
    expect(screen.getByRole("link", { name: "web.staging-pr-7-g1.preview.example.com" })).toBeVisible();
    expect(screen.getByText("Recently closed")).toBeVisible();
    expect(screen.getByText("Old merged PR")).toBeVisible();
    expect(screen.getByTitle("bkp_verified")).toHaveTextContent(/staging backup ·/);
    expect(screen.getAllByText("users")).toHaveLength(2);
    expect(screen.getByText("Empty · Database in another environment")).toBeVisible();
    expect(screen.getByText("Empty · Agent update needed")).toBeVisible();
    expect(screen.getByRole("link", { name: "Server updates" })).toHaveAttribute("href", `/servers/${SERVER}/updates`);
    expect(screen.getByText("Empty · Incompatible setting --skip-grant-tables")).toBeVisible();
    expect(screen.getByText("Empty · Login verification failed")).toBeVisible();
    expect(screen.getByText("Restoring backup")).toBeVisible();

    await user.click(screen.getByRole("button", { name: "More actions for pull request 7" }));
    await user.click(screen.getByRole("menuitem", { name: "Revoke approval" }));
    expect(revokeCalls).toEqual(["pvw_live"]);

    await expectAccessible(container);
  });

  it("offers Retry on limit_reached and failed previews and avoids ListPreviews on tabs when disabled", async () => {
    const user = userEvent.setup();
    let listCalls = 0;

    // 1. On Overview when previewsEnabled is false, AppTabs must not call ListPreviews.
    renderAt(
      "/apps/svc_web",
      baseApi({
        previews: {
          listPreviews: () => {
            listCalls++;
            return { previews: [] };
          },
        },
      }),
    );
    await screen.findByRole("link", { name: "Previews" });
    expect(listCalls).toBe(0);
    cleanup();

    // 2. limit_reached and deploy_failed previews each offer a Retry action.
    const sha = "3333333333333333333333333333333333333333";
    const overLimit = create(PreviewSchema, {
      id: "pvw_limit",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr10",
      environmentName: "staging-pr-10-g1",
      branch: "feat/limit",
      headCommit: sha,
      authorizedCommit: sha,
      authorizedBy: "mira",
      generation: 1,
      state: PreviewState.WAITING,
      pullRequest: 10,
      pullRequestTitle: "Waiting for slot",
      waitingReasonCode: "limit_reached",
      waitingReason: "Waiting for a preview slot (2 of 2 in use).",
      capabilities: ["deploy"],
      createdAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
    });
    const failed = create(PreviewSchema, {
      id: "pvw_fail",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr11",
      environmentName: "staging-pr-11-g1",
      branch: "feat/fail",
      commit: sha,
      headCommit: sha,
      authorizedCommit: sha,
      authorizedBy: "mira",
      generation: 1,
      state: PreviewState.WAITING,
      pullRequest: 11,
      pullRequestTitle: "Failed build",
      waitingReasonCode: "deploy_failed",
      waitingReason: "The preview deploy failed.",
      capabilities: ["deploy"],
      createdAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
    });

    const { container } = renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({
            previews: [overLimit, failed],
            policy: enabledPolicy,
            activeCount: 2,
          }),
        },
      }),
    );

    expect(await screen.findByRole("heading", { name: /#10 Waiting for slot/ })).toBeVisible();
    expect(screen.getByText("Failed")).toBeVisible();
    const retryButtons = screen.getAllByRole("button", { name: "Retry" });
    expect(retryButtons).toHaveLength(2);
    const firstRetry = retryButtons[0];
    if (!firstRetry) throw new Error("expected first Retry button");
    await user.click(firstRetry);
    expect(await screen.findByRole("dialog", { name: "Approve pull request #10" })).toBeVisible();
    await expectAccessible(container);
  });

  it("lets a member approve a same-repo PR with shared-values, edit preview rules, and save rules for an unconfirmed wildcard cert", async () => {
    const user = userEvent.setup();
    const approveCalls: ApprovePreviewRequest[] = [];
    const policyCalls: { zone: string; maxPreviews: number; ttlDays: number; repository: string }[] = [];
    const sha = "2222222222222222222222222222222222222222";

    const waiting = create(PreviewSchema, {
      id: "pvw_s3",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr50",
      environmentName: "staging-pr-50-g1",
      branch: "feat/shared",
      generation: 1,
      state: PreviewState.WAITING,
      pullRequest: 50,
      pullRequestTitle: "Needs shared values",
      pullRequestAuthor: "octocat",
      headCommit: sha,
      headPushedBy: "octocat",
      fork: false,
      waitingReasonCode: "needs_approval",
      waitingReason: "Waiting for approval.",
      capabilities: ["deploy"],
      createdAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
    });

    const { container } = renderAt(
      "/apps/svc_web/previews",
      baseApi({
        domains: {
          listDnsProviders: () => ({ providers: [{ id: "dnp_1", name: "cf", zones: ["example.com"] }] }),
        },
        gitProviders: {
          listGitRepositories: () => ({ repositories: [{ fullName: "acme/web", private: true }] }),
        },
        previews: {
          listPreviews: () => ({
            previews: [waiting],
            sourceEnvironmentId: ENV,
            sourceEnvironmentName: "staging",
            policy: enabledPolicy,
            activeCount: 1,
            sharedValueCount: 2,
            wildcardCertUnconfirmed: true,
          }),
          approvePreview: (req) => {
            approveCalls.push(req);
            return { preview: create(PreviewSchema, { ...waiting, state: PreviewState.DEPLOYING }) };
          },
          planPreviewPolicy: (req) => {
            policyCalls.push({
              zone: req.zone,
              maxPreviews: req.maxPreviews,
              ttlDays: req.ttlDays,
              repository: req.repository,
            });
            return { policy: enabledPolicy };
          },
        },
      }),
    );

    // Deferred item 2: wildcard cert unconfirmed banner offers Save rules.
    expect(await screen.findByText("Preview wildcard certificate needs confirmation")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Save rules" }));
    expect(policyCalls).toHaveLength(1);
    expect(policyCalls[0]?.zone).toBe("preview.example.com");

    // Edit preview rules from the Preview rules panel.
    await user.click(screen.getByRole("button", { name: "Edit" }));
    const rulesDialog = await screen.findByRole("dialog", { name: "Preview rules" });
    // U2, U3, U4, U5, U6 checks on the rules editor.
    expect(within(rulesDialog).getByText("From staging")).toBeVisible();
    expect(within(rulesDialog).getByText(/Previews serve under \*\.preview\.example\.com\./)).toBeVisible();
    expect(within(rulesDialog).getByLabelText("DNS provider")).toHaveDisplayValue("Cloudflare");
    expect(within(rulesDialog).getByLabelText("Maximum open previews")).toHaveDisplayValue("5 previews");
    expect(within(rulesDialog).getByLabelText("Close after")).toHaveDisplayValue("7 days");
    await user.click(within(rulesDialog).getByRole("button", { name: "Review plan" }));
    expect(policyCalls).toHaveLength(2);

    // Approve with shared-values toggled on (off by default for a fresh waiting PR).
    await user.click(screen.getByRole("button", { name: "Approve" }));
    const approveDialog = await screen.findByRole("dialog", { name: "Approve pull request #50" });
    const sharedSwitch = within(approveDialog).getByRole("switch", { name: "Shared values" });
    expect(sharedSwitch).not.toBeChecked();
    await user.click(sharedSwitch);
    expect(sharedSwitch).toBeChecked();
    await user.click(within(approveDialog).getByRole("switch", { name: "Database seed" }));
    await user.click(within(approveDialog).getByRole("button", { name: "Approve" }));
    expect(approveCalls).toHaveLength(1);
    expect(approveCalls[0]?.capabilities).toEqual(["deploy", "shared-values", "seed"]);

    await expectAccessible(container);
  });

  it("keeps Shared values off by default on a live shared-values generation and notes the effect (Low 3 & U2)", async () => {
    const user = userEvent.setup();
    const liveShared = create(PreviewSchema, {
      id: "pvw_m2",
      projectId: "prj_1",
      sourceEnvironmentId: ENV,
      environmentId: "env_pr51",
      environmentName: "staging-pr-51-g1",
      branch: "feat/live-shared",
      generation: 1,
      state: PreviewState.ACTIVE,
      pullRequest: 51,
      pullRequestTitle: "Live shared PR",
      pullRequestAuthor: "octocat",
      commit: "1111111111111111111111111111111111111111",
      headCommit: "2222222222222222222222222222222222222222",
      headPushedBy: "octocat",
      fork: false,
      waitingReasonCode: "needs_approval",
      waitingReason: "New commit waits for approval.",
      capabilities: ["deploy", "shared-values"],
      urls: ["https://pr51-g1-web.preview.example.com"],
      createdAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
    });

    const { container } = renderAt(
      "/apps/svc_web/previews",
      baseApi({
        previews: {
          listPreviews: () => ({
            previews: [liveShared],
            sourceEnvironmentName: "staging",
            policy: create(PreviewPolicySchema, { ...enabledPolicy, seed: false }),
            activeCount: 1,
            sharedValueCount: 1,
          }),
        },
      }),
    );

    // U2: card shows human-readable capability names, never raw IDs.
    expect(await screen.findByText("Deploy, Shared values")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Approve" }));
    const approveDialog = await screen.findByRole("dialog", { name: "Approve pull request #51" });
    expect(within(approveDialog).queryByRole("switch", { name: "Database seed" })).not.toBeInTheDocument();
    const sharedSwitch = within(approveDialog).getByRole("switch", { name: "Shared values" });
    expect(sharedSwitch).not.toBeChecked();
    expect(
      within(approveDialog).getByText("Approving without shared values starts the new commit without shared values."),
    ).toBeVisible();
    expect(
      within(approveDialog).getByText(
        "Changing capabilities starts a new generation with fresh storage and tears down the old one.",
      ),
    ).toBeVisible();
    await user.click(sharedSwitch);
    expect(sharedSwitch).toBeChecked();
    expect(
      within(approveDialog).queryByText("Approving without shared values starts the new commit without shared values."),
    ).not.toBeInTheDocument();
    expect(
      within(approveDialog).queryByText(
        "Changing capabilities starts a new generation with fresh storage and tears down the old one.",
      ),
    ).not.toBeInTheDocument();

    await expectAccessible(container);
  });
});
