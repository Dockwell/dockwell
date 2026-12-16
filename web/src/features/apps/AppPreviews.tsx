// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { type Preview, type PreviewPolicy, PreviewSelection, PreviewService, PreviewState } from "@dockwell/api";
import {
  Button,
  ButtonLink,
  Callout,
  Loading,
  Sheet,
  SkeletonCard,
  StatusBadge,
  Tag,
  TextField,
  Toast,
} from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { useMemo, useState } from "react";

import { sentence } from "../../lib/errors";
import { formatClock, formatDay } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { ActionMenu, type MenuAction } from "../shell/ActionMenu";
import { EmptyState } from "../shell/EmptyState";
import { useApp } from "./AppContext";
import { environmentOf } from "./app";
import { shortCommit } from "./Build";
import { PreviewApproveSheet } from "./PreviewApproveSheet";
import { PreviewRulesSheet, useSleepAfterLabel } from "./PreviewRulesSheet";
import { usePlaces } from "./useServices";
import "./AppPreviews.css";

const APPROVAL_CODES = new Set([
  "needs_approval",
  "fork_needs_passkey",
  "authorization_revoked",
  "pr_reopened",
  "policy_changed",
  "source_protected",
]);

const RETRY_CODES = new Set(["limit_reached", "deploy_failed"]);

function isClosed(state: PreviewState): boolean {
  return state === PreviewState.CLOSED || state === PreviewState.EXPIRED;
}

function needsApproval(p: Preview): boolean {
  if (isClosed(p.state) || p.state === PreviewState.CLOSING || p.state === PreviewState.DEPLOYING) return false;
  if (p.waitingReasonCode && APPROVAL_CODES.has(p.waitingReasonCode)) return true;
  if (p.pullRequest > 0 && p.headCommit !== "" && p.headCommit !== p.commit && p.authorizedCommit !== p.headCommit) {
    return true;
  }
  return false;
}

function needsRetry(p: Preview): boolean {
  if (isClosed(p.state) || p.state === PreviewState.CLOSING || p.state === PreviewState.DEPLOYING) return false;
  return Boolean(p.waitingReasonCode && RETRY_CODES.has(p.waitingReasonCode));
}

function displayHost(url: string): string {
  return url.replace(/^https?:\/\//, "").replace(/\/$/, "");
}

/**
 * App · Previews tab (ADR 0139, slice 2). Lists open pull request and branch
 * previews for the app's source environment, lets a member approve one exact
 * commit (with passkey step-up for forks), revoke an authorization, close or
 * redeploy a preview, and shows read-only preview rules and recently closed
 * tombstones.
 */
export function AppPreviews() {
  const { t } = useLingui();
  const { service } = useApp();
  const places = usePlaces();
  const transport = useTransport();
  const changeSheet = useChangeSheet();
  const may = useMay();
  const [feedback, setFeedback] = useState<{
    tone: "healthy" | "warning" | "critical" | "info";
    title: string;
    description?: string;
  } | null>(null);

  const envId = environmentOf(service);
  const place = places.place(envId);
  const projectId = place?.scope ?? "";

  const query = useQuery(
    PreviewService.method.listPreviews,
    { project: projectId, environment: envId, includeClosed: true },
    {
      enabled: envId !== "" && projectId !== "",
      refetchInterval: (q) => {
        const list = q.state.data?.previews ?? [];
        const activeMoving = list.some((p) => p.state === PreviewState.DEPLOYING || p.state === PreviewState.CLOSING);
        return activeMoving ? 2_500 : 15_000;
      },
    },
  );

  const [confirmWake, setConfirmWake] = useState<Preview | null>(null);
  const [approving, setApproving] = useState<Preview | null>(null);
  const [openingBranch, setOpeningBranch] = useState(false);
  const [editingRules, setEditingRules] = useState(false);
  const [savingCertRules, setSavingCertRules] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);

  const here = { environment: envId };
  const mayApprove = may(PreviewService.method.approvePreview, here);
  const mayRevoke = may(PreviewService.method.revokePreviewAuthorization, here);
  const mayClose = may(PreviewService.method.closePreview, here);
  const mayOpen = may(PreviewService.method.openPreview, here);
  const mayRedeploy = may(PreviewService.method.redeployPreview, here);
  const maySleep = may(PreviewService.method.sleepPreview, here);
  const mayWake = may(PreviewService.method.wakePreview, here);
  const mayPlanPolicy = may(PreviewService.method.planPreviewPolicy, here);

  const previews = query.data?.previews ?? [];
  const policy = query.data?.policy;
  const enabled = Boolean(policy?.enabled);
  const editorWarning = query.data?.editorWarning ?? "";
  const missingPRPerm = Boolean(query.data?.pullRequestsPermissionMissing);
  const missingPRWrite = Boolean(query.data?.pullRequestsWriteMissing);
  const wildcardCertUnconfirmed = Boolean(query.data?.wildcardCertUnconfirmed);
  const sharedValueCount = query.data?.sharedValueCount ?? 0;
  const permissionsUrl = query.data?.permissionsUrl ?? "";
  const activeCount = query.data?.activeCount ?? 0;
  const maxPreviews = policy?.maxPreviews || 5;
  const sourceEnvName = query.data?.sourceEnvironmentName ?? place?.name ?? "";

  const { openPreviews, closedPreviews } = useMemo(() => {
    const open: Preview[] = [];
    const closed: Preview[] = [];
    for (const p of previews) {
      if (isClosed(p.state)) {
        closed.push(p);
      } else {
        open.push(p);
      }
    }
    return { openPreviews: open, closedPreviews: closed };
  }, [previews]);

  const handlePower = async (p: Preview, startStopped = false) => {
    if (p.asleep && p.sleepReason === "manual_stop" && !startStopped) {
      setConfirmWake(p);
      return;
    }
    setBusyId(p.id);
    try {
      const client = createClient(PreviewService, transport);
      const request = { id: p.id, project: p.projectId };
      if (p.asleep) {
        const { preview } = await client.wakePreview({ ...request, startStopped });
        if (!startStopped && maySleep.allowed && preview?.sleepReason === "manual_stop") setConfirmWake(preview);
      } else await client.sleepPreview(request);
      await query.refetch();
    } catch (err) {
      setFeedback({
        tone: "critical",
        title: p.asleep ? t`Can't wake preview` : t`Can't put preview to sleep`,
        description: sentence(err),
      });
    } finally {
      setBusyId(null);
    }
  };

  const handleClose = async (p: Preview) => {
    setBusyId(p.id);
    try {
      const client = createClient(PreviewService, transport);
      const res = await client.closePreview({ id: p.id, project: p.projectId });
      if (res.change?.id) {
        changeSheet.open({ kind: "change", id: res.change.id });
      } else {
        setFeedback({
          tone: "healthy",
          title: p.pullRequest > 0 ? t`Closed preview #${p.pullRequest}` : t`Closed preview ${p.branch}`,
        });
      }
      void query.refetch();
    } catch (err) {
      setFeedback({
        tone: "critical",
        title: t`Can't close preview`,
        description: sentence(err),
      });
    } finally {
      setBusyId(null);
    }
  };

  const handleRedeploy = async (p: Preview) => {
    setBusyId(p.id);
    try {
      const client = createClient(PreviewService, transport);
      const res = await client.redeployPreview({ id: p.id, project: p.projectId });
      if (res.change?.id) {
        changeSheet.open({ kind: "change", id: res.change.id });
      }
      void query.refetch();
    } catch (err) {
      setFeedback({
        tone: "critical",
        title: t`Can't redeploy preview`,
        description: sentence(err),
      });
    } finally {
      setBusyId(null);
    }
  };

  const handleRevoke = async (p: Preview) => {
    setBusyId(p.id);
    try {
      const client = createClient(PreviewService, transport);
      await client.revokePreviewAuthorization({
        id: p.id,
        project: p.projectId,
        commit: p.headCommit || p.commit,
      });
      setFeedback({
        tone: "healthy",
        title: t`Revoked approval for ${shortCommit(p.headCommit || p.commit)}`,
      });
      void query.refetch();
    } catch (err) {
      setFeedback({
        tone: "critical",
        title: t`Can't revoke approval`,
        description: sentence(err),
      });
    } finally {
      setBusyId(null);
    }
  };

  const handleSaveRulesForCert = async () => {
    if (!policy) return;
    setSavingCertRules(true);
    try {
      const client = createClient(PreviewService, transport);
      const res = await client.planPreviewPolicy({
        id: envId,
        project: projectId,
        enabled: policy.enabled,
        server: policy.server,
        zone: policy.zone,
        dnsProvider: policy.dnsProvider,
        repository: policy.repositoryName,
        repositoryId: policy.repositoryId,
        selection: policy.selection,
        label: policy.label,
        includeDrafts: policy.includeDrafts,
        seed: policy.seed,
        seedLimitGib: policy.seedLimitGib,
        maxPreviews: policy.maxPreviews,
        ttlDays: policy.ttlDays,
        sleepAfter: policy.sleepAfter,
        memoryGib: policy.memoryGib,
      });
      if (res.change?.id) {
        changeSheet.open({ kind: "change", id: res.change.id });
      }
      void query.refetch();
    } catch (err) {
      setFeedback({
        tone: "critical",
        title: t`Can't save preview rules`,
        description: sentence(err),
      });
    } finally {
      setSavingCertRules(false);
    }
  };

  if (query.isPending || places.isPending) {
    return (
      <Loading label={t`Loading previews`}>
        <div className="app-previews-layout">
          <div className="app-previews-main">
            <SkeletonCard lines={3} />
            <SkeletonCard lines={3} />
          </div>
          <div className="app-previews-aside">
            <SkeletonCard lines={4} />
          </div>
        </div>
      </Loading>
    );
  }

  if (query.error) {
    return (
      <Callout
        tone="critical"
        title={t`Can't load previews`}
        actions={
          <Button size="sm" icon="refresh" loading={query.isFetching} onClick={() => void query.refetch()}>
            <Trans>Try again</Trans>
          </Button>
        }
      >
        {sentence(query.error)}
      </Callout>
    );
  }

  if (!enabled && openPreviews.length === 0 && closedPreviews.length === 0) {
    return (
      <>
        <EmptyState
          icon="branch"
          title={<Trans>Previews aren't enabled for this environment</Trans>}
          action={
            mayPlanPolicy.allowed ? (
              <Button size="lg" icon="settings" onClick={() => setEditingRules(true)}>
                <Trans>Set up preview rules</Trans>
              </Button>
            ) : (
              <RouterButtonLink to="/settings/integrations" size="lg">
                <Trans>Connect GitHub</Trans>
              </RouterButtonLink>
            )
          }
        >
          <p>
            <Trans>Enable preview rules to open a preview for each pull request or branch.</Trans>
          </p>
        </EmptyState>
        {editingRules ? (
          <PreviewRulesSheet
            projectId={projectId}
            environmentId={envId}
            environmentName={sourceEnvName}
            policy={policy}
            onPlanned={(changeId) => {
              setEditingRules(false);
              changeSheet.open({ kind: "change", id: changeId });
              void query.refetch();
            }}
            onClose={() => setEditingRules(false)}
          />
        ) : null}
      </>
    );
  }

  const awake = openPreviews.filter((p) => p.state === PreviewState.ACTIVE && !p.asleep).length;
  const freeSlots = Math.max(0, maxPreviews - activeCount);

  return (
    <div className="app-previews-layout">
      <section className="app-previews-main" aria-labelledby="previews-heading">
        <div className="app-previews-head">
          <div className="app-previews-head-left">
            <h2 id="previews-heading" className="heading" style={{ margin: 0 }}>
              <Trans>Pull request previews</Trans>
            </h2>
            <span className="app-previews-summary">
              {t`${openPreviews.length} open · ${awake} awake · ${freeSlots} of ${maxPreviews} slots free`}
            </span>
          </div>
          {enabled && mayOpen.allowed ? (
            <Button size="sm" variant="secondary" icon="branch" onClick={() => setOpeningBranch(true)}>
              <Trans>Preview a branch</Trans>
            </Button>
          ) : null}
        </div>

        {editorWarning ? (
          <Callout tone="warning" title={t`Preview rules need a new editor`}>
            {editorWarning}
          </Callout>
        ) : missingPRPerm ? (
          <Callout
            tone="warning"
            title={t`Pull request previews need GitHub permission`}
            actions={
              permissionsUrl ? (
                <ButtonLink
                  size="sm"
                  variant="secondary"
                  icon="external"
                  href={permissionsUrl}
                  target="_blank"
                  rel="noreferrer"
                >
                  <Trans>Update permissions on GitHub</Trans>
                </ButtonLink>
              ) : undefined
            }
          >
            <Trans>Grant Pull requests permission on GitHub to open pull request previews.</Trans>
          </Callout>
        ) : wildcardCertUnconfirmed ? (
          <Callout
            tone="warning"
            title={t`Preview wildcard certificate needs confirmation`}
            actions={
              mayPlanPolicy.allowed ? (
                <Button
                  size="sm"
                  variant="secondary"
                  loading={savingCertRules}
                  onClick={() => void handleSaveRulesForCert()}
                >
                  <Trans>Save rules</Trans>
                </Button>
              ) : undefined
            }
          >
            <Trans>Save preview rules to pair the wildcard certificate with the preview server.</Trans>
          </Callout>
        ) : missingPRWrite ? (
          <Callout
            tone="info"
            title={t`Pull request comments need write permission`}
            actions={
              permissionsUrl ? (
                <ButtonLink
                  size="sm"
                  variant="secondary"
                  icon="external"
                  href={permissionsUrl}
                  target="_blank"
                  rel="noreferrer"
                >
                  <Trans>Update permissions on GitHub</Trans>
                </ButtonLink>
              ) : undefined
            }
          >
            <Trans>Grant Pull requests (read and write) on GitHub to post preview comments on pull requests.</Trans>
          </Callout>
        ) : null}

        {openPreviews.length === 0 ? (
          <EmptyState
            icon="branch"
            title={<Trans>No open previews yet</Trans>}
            action={
              enabled && mayOpen.allowed ? (
                <Button size="lg" icon="branch" onClick={() => setOpeningBranch(true)}>
                  <Trans>Preview a branch</Trans>
                </Button>
              ) : undefined
            }
          >
            <p>
              <Trans>Open a pull request on GitHub or preview a branch by hand.</Trans>
            </p>
          </EmptyState>
        ) : (
          openPreviews.map((p) => (
            <PreviewCard
              key={p.id}
              preview={p}
              server={policy?.server}
              busy={busyId === p.id}
              mayApprove={mayApprove}
              mayRevoke={mayRevoke}
              mayClose={mayClose}
              mayRedeploy={mayRedeploy}
              mayPower={p.asleep && p.sleepReason !== "manual_stop" ? mayWake : maySleep}
              onPower={() => void handlePower(p)}
              onEditRules={mayPlanPolicy.allowed ? () => setEditingRules(true) : undefined}
              onApprove={() => setApproving(p)}
              onClose={() => void handleClose(p)}
              onRedeploy={() => void handleRedeploy(p)}
              onRevoke={() => void handleRevoke(p)}
              onViewChange={(changeId) => changeSheet.open({ kind: "change", id: changeId })}
            />
          ))
        )}
      </section>

      <aside className="app-previews-aside">
        {policy ? (
          <PreviewRulesPanel
            policy={policy}
            activeCount={activeCount}
            canEdit={mayPlanPolicy.allowed}
            onEdit={() => setEditingRules(true)}
          />
        ) : null}
        {closedPreviews.length > 0 ? <RecentlyClosedPanel previews={closedPreviews} /> : null}
      </aside>

      {confirmWake ? (
        <Sheet
          open
          onClose={() => setConfirmWake(null)}
          title={t`Start containers a person stopped?`}
          footer={
            <>
              <Button variant="ghost" onClick={() => setConfirmWake(null)}>
                <Trans>Cancel</Trans>
              </Button>
              <Button
                variant="primary"
                onClick={() => {
                  setConfirmWake(null);
                  void handlePower(confirmWake, true);
                }}
              >
                <Trans>Start containers</Trans>
              </Button>
            </>
          }
        >
          <p>
            <Trans>Waking this preview will start the containers a person stopped on {confirmWake.branch}.</Trans>
          </p>
        </Sheet>
      ) : null}
      {approving ? (
        <PreviewApproveSheet
          preview={approving}
          seedEnabled={policy?.seed === true}
          sharedValueCount={sharedValueCount}
          onApproved={(msg) => {
            setFeedback({ tone: "healthy", title: msg.title, description: msg.description });
            void query.refetch();
          }}
          onClose={() => setApproving(null)}
        />
      ) : null}

      {editingRules ? (
        <PreviewRulesSheet
          projectId={projectId}
          environmentId={envId}
          environmentName={sourceEnvName}
          policy={policy}
          onPlanned={(changeId) => {
            setEditingRules(false);
            changeSheet.open({ kind: "change", id: changeId });
            void query.refetch();
          }}
          onClose={() => setEditingRules(false)}
        />
      ) : null}

      {openingBranch ? (
        <OpenBranchSheet
          projectId={projectId}
          environmentId={envId}
          onPlanned={(changeId) => {
            setOpeningBranch(false);
            changeSheet.open({ kind: "change", id: changeId });
            void query.refetch();
          }}
          onClose={() => setOpeningBranch(false)}
        />
      ) : null}

      {feedback ? (
        <div className="dw-toaster">
          <Toast
            tone={feedback.tone}
            title={feedback.title}
            description={feedback.description}
            duration={6000}
            onClose={() => setFeedback(null)}
          />
        </div>
      ) : null}
    </div>
  );
}

function PreviewCard({
  preview,
  server,
  busy,
  mayApprove,
  mayRevoke,
  mayClose,
  mayRedeploy,
  mayPower,
  onPower,
  onEditRules,
  onApprove,
  onClose,
  onRedeploy,
  onRevoke,
  onViewChange,
}: {
  preview: Preview;
  server: string | undefined;
  busy: boolean;
  mayApprove: { allowed: boolean; off: { disabled?: boolean; title?: string } };
  mayRevoke: { allowed: boolean; off: { disabled?: boolean; title?: string } };
  mayClose: { allowed: boolean; off: { disabled?: boolean; title?: string } };
  mayPower: { off: { disabled?: boolean; title?: string } };
  onPower: () => void;
  onEditRules: (() => void) | undefined;
  mayRedeploy: { allowed: boolean; off: { disabled?: boolean; title?: string } };
  onApprove: () => void;
  onClose: () => void;
  onRedeploy: () => void;
  onRevoke: () => void;
  onViewChange: (changeId: string) => void;
}) {
  const { t, i18n } = useLingui();
  const time = useTimeWords();
  const seedReasons: Record<string, string> = {
    disabled: t`Seeding is off`,
    not_approved: t`Seed access wasn’t granted`,
    fork: t`Forks start empty`,
    protected: t`Protected source`,
    protected_backup: t`Backup taken while protected`,
    shared_backup: t`Database shared at backup`,
    shared_database: t`Shared database`,
    unknown_origin: t`Unverified backup origin`,
    unsupported_engine: t`Unsupported database`,
    different_release: t`Different database release`,
    different_server: t`Backup or database on another server`,
    external_database: t`Database in another environment`,
    update_agent: t`Agent update needed`,
    change_blocked: t`Deployment blocked`,
    change_discarded: t`Deployment discarded`,
    change_failed: t`Deployment failed`,
    no_data_volume: t`No dedicated data volume`,
    not_cluster_dump: t`No full database dump`,
    no_backup: t`No completed backup`,
    over_limit: t`Backup exceeds the size limit`,
    insufficient_space: t`Not enough disk space`,
    backup_unavailable: t`Backup unavailable`,
    login_verification_failed: t`Login verification failed`,
    restore_failed: t`Restore failed`,
  };
  const titleId = `preview-${preview.id}`;
  const approveNeeded = needsApproval(preview);
  const retryNeeded = !approveNeeded && needsRetry(preview);
  const primaryUrl = preview.urls[0];
  const headCommit = preview.headCommit || preview.commit;
  const hasNewerHead = preview.commit !== "" && headCommit !== "" && headCommit !== preview.commit;
  const canRevoke = preview.pullRequest > 0 && preview.authorizedCommit !== "" && !preview.authorizationRevoked;

  const crashed = preview.asleep && preview.sleepReason === "crashed";
  const redeploy = preview.pullRequest > 0 ? mayApprove : mayRedeploy;
  const badge = (() => {
    switch (preview.state) {
      case PreviewState.ACTIVE:
        if (crashed) return <StatusBadge status="down" label={t`Crashed`} />;
        return preview.asleep ? (
          <StatusBadge status="stopped" label={t`Asleep`} />
        ) : (
          <StatusBadge status="healthy" label={t`Active`} />
        );
      case PreviewState.DEPLOYING:
        return <StatusBadge status="deploying" label={t`Building`} />;
      case PreviewState.CLOSING:
        return <StatusBadge status="stopped" label={t`Closing`} />;
      default:
        if (preview.waitingReasonCode === "deploy_failed") {
          return <StatusBadge status="down" label={t`Failed`} />;
        }
        return <StatusBadge status="degraded" label={approveNeeded ? t`Waiting for approval` : t`Waiting`} />;
    }
  })();

  const menuActions: MenuAction[] = [];
  if (approveNeeded) {
    menuActions.push({
      id: "approve",
      icon: preview.fork ? "key" : "deploy",
      label: preview.fork ? t`Approve with passkey` : t`Approve`,
      ...mayApprove.off,
      disabled: busy || mayApprove.off.disabled,
      onSelect: onApprove,
    });
  } else if (retryNeeded && preview.pullRequest > 0) {
    menuActions.push({
      id: "retry",
      icon: preview.fork ? "key" : "refresh",
      label: t`Retry`,
      ...mayApprove.off,
      disabled: busy || mayApprove.off.disabled,
      onSelect: onApprove,
    });
  }
  if (primaryUrl && preview.state === PreviewState.ACTIVE && approveNeeded) {
    menuActions.push({
      id: "open",
      icon: "external",
      label: t({ message: "Open", context: "open a preview at its URL" }),
      href: primaryUrl,
    });
  }
  if (preview.pullRequest === 0) {
    menuActions.push({
      id: "redeploy",
      icon: "deploy",
      label: t`Redeploy`,
      ...mayRedeploy.off,
      disabled: busy || mayRedeploy.off.disabled,
      onSelect: onRedeploy,
    });
  }
  if (preview.state === PreviewState.ACTIVE || (preview.state === PreviewState.WAITING && preview.asleep)) {
    menuActions.push({
      id: preview.asleep ? "wake" : "sleep",
      icon: preview.asleep ? "sun" : "moon",
      label: preview.asleep ? t`Wake` : t`Sleep`,
      ...mayPower.off,
      disabled: busy || mayPower.off.disabled,
      onSelect: onPower,
    });
  }
  if (canRevoke) {
    menuActions.push({
      id: "revoke",
      icon: "undo",
      label: t`Revoke approval`,
      ...mayRevoke.off,
      disabled: busy || mayRevoke.off.disabled,
      onSelect: onRevoke,
    });
  }
  if (preview.changeId) {
    menuActions.push({
      id: "change",
      icon: "terminal",
      label: t`View deploy`,
      onSelect: () => onViewChange(preview.changeId),
    });
  }
  menuActions.push({
    id: "close",
    icon: "trash",
    label: t`Close preview`,
    danger: true,
    ...mayClose.off,
    disabled: busy || mayClose.off.disabled,
    onSelect: onClose,
  });

  const primaryAction = approveNeeded ? (
    <Button
      size="sm"
      variant="primary"
      icon={preview.fork ? "key" : "deploy"}
      disabled={busy || mayApprove.off.disabled}
      title={mayApprove.off.title}
      onClick={onApprove}
    >
      <Trans>Approve</Trans>
    </Button>
  ) : retryNeeded && preview.pullRequest > 0 ? (
    <Button
      size="sm"
      variant="secondary"
      icon={preview.fork ? "key" : "refresh"}
      disabled={busy || mayApprove.off.disabled}
      title={mayApprove.off.title}
      onClick={onApprove}
    >
      <Trans>Retry</Trans>
    </Button>
  ) : crashed && preview.state === PreviewState.ACTIVE ? (
    <Button
      size="sm"
      variant="primary"
      icon="deploy"
      disabled={busy || redeploy.off.disabled}
      title={redeploy.off.title}
      onClick={preview.pullRequest > 0 ? onApprove : onRedeploy}
    >
      <Trans>Redeploy</Trans>
    </Button>
  ) : preview.state === PreviewState.ACTIVE && primaryUrl ? (
    <ButtonLink size="sm" variant="secondary" icon="external" href={primaryUrl} target="_blank" rel="noreferrer">
      <Trans context="open a preview at its URL">Open</Trans>
    </ButtonLink>
  ) : preview.state === PreviewState.DEPLOYING && preview.changeId ? (
    <Button size="sm" variant="secondary" icon="terminal" onClick={() => onViewChange(preview.changeId)}>
      <Trans>Build log</Trans>
    </Button>
  ) : null;

  const menuLabel =
    preview.pullRequest > 0
      ? t`More actions for pull request ${preview.pullRequest}`
      : t`More actions for preview ${preview.branch}`;

  const sleepsAt = preview.sleepsAt ? formatClock(timestampDate(preview.sleepsAt), i18n.locale) : "";
  const overBudget = preview.sleepReason === "over_budget";
  const required = i18n.number(Number(preview.sleepRequiredBytes) / 2 ** 30, {
    maximumFractionDigits: 2,
    roundingMode: "ceil",
  });
  const allocation = preview.sleepAllocationGib;
  const activity = () => {
    switch (preview.sleepReason) {
      case "crashed": {
        const code = preview.sleepExitCode;
        return t`Exit code ${code}`;
      }
      case "manual_stop":
        return t`Stopped by a person. Choose Wake to start the containers`;
      case "interrupted":
        return t`Wake interrupted. The next request will try again`;
      case "recovery_pending":
        return t`Asleep. The agent is restoring preview state`;
      case "health_failed":
        return t`Asleep. Health checks failed during wake`;
      case "over_budget":
        return preview.asleep
          ? t`Can't wake: needs ${required} GiB, allocation is ${allocation} GiB`
          : t`Won't sleep: needs ${required} GiB, allocation is ${allocation} GiB`;
      default:
        return preview.asleep ? t`Asleep, wakes on request` : sleepsAt ? t`Awake, sleeps at ${sleepsAt}` : t`Awake`;
    }
  };
  const created = preview.createdAt ? time.ago(timestampDate(preview.createdAt), Date.now()) : "";
  const expires = preview.expiresAt ? formatDay(timestampDate(preview.expiresAt), i18n.locale) : "";

  return (
    <article className="dw-panel" aria-labelledby={titleId}>
      <div className="preview-card-head">
        <div className="preview-card-title-wrap">
          <div className="preview-card-title-row">
            <h3 id={titleId} className="preview-card-title">
              {preview.pullRequest > 0 ? (
                <>
                  <span className="preview-card-number">#{preview.pullRequest}</span>{" "}
                  {preview.pullRequestTitle || preview.branch}
                </>
              ) : (
                preview.branch
              )}
            </h3>
            {badge}
            {preview.fork ? <Tag>{t`Fork`}</Tag> : null}
          </div>
          <span className="preview-card-sub">
            <code className="code-sm">{preview.branch}</code>
            {preview.pullRequestAuthor ? ` · ${preview.pullRequestAuthor}` : ""}
            {` · g${preview.generation}`}
            {created ? ` · ${created}` : ""}
          </span>
        </div>
        <div className="preview-card-actions">
          {primaryAction}
          <ActionMenu
            label={menuLabel}
            actions={menuActions}
            trigger={(props) => <Button size="sm" variant="ghost" icon="more" {...props} />}
          />
        </div>
      </div>

      <dl className="preview-card-facts">
        <div className="preview-card-fact preview-card-fact-url">
          <dt>
            <Trans>URL</Trans>
          </dt>
          <dd>
            {primaryUrl && preview.state === PreviewState.ACTIVE ? (
              <a className="preview-card-url" href={primaryUrl} target="_blank" rel="noreferrer">
                {displayHost(primaryUrl)}
              </a>
            ) : primaryUrl ? (
              <code className="preview-card-url-muted">{displayHost(primaryUrl)}</code>
            ) : preview.state === PreviewState.ACTIVE ? (
              <span className="preview-card-meta">
                <Trans>No routes</Trans>
              </span>
            ) : (
              <span className="preview-card-meta">
                <Trans>Assigned when deployed</Trans>
              </span>
            )}
          </dd>
        </div>

        <div className="preview-card-fact">
          <dt>
            <Trans>Commit</Trans>
          </dt>
          <dd>
            <code className="code-sm">{shortCommit(preview.commit || headCommit)}</code>
            {hasNewerHead ? (
              <span className="preview-card-meta">
                <Trans>New commit {shortCommit(headCommit)} waiting</Trans>
              </span>
            ) : preview.authorizedBy && !preview.authorizationRevoked ? (
              <span className="preview-card-meta">
                <Trans>Approved by {preview.authorizedBy}</Trans>
              </span>
            ) : null}
          </dd>
        </div>

        <div className="preview-card-fact">
          <dt>
            <Trans>Capabilities</Trans>
          </dt>
          <dd>
            <span>
              {(preview.capabilities.length > 0 ? preview.capabilities : ["deploy"])
                .map((cap) => {
                  switch (cap) {
                    case "deploy":
                      return t`Deploy`;
                    case "shared-values":
                      return t`Shared values`;
                    case "seed":
                      return t`Seed`;
                    default:
                      return cap;
                  }
                })
                .join(", ")}
            </span>
          </dd>
        </div>

        {preview.seed.map((s) => {
          const age = s.takenAt ? time.ago(timestampDate(s.takenAt), Date.now()) : "";
          const setting = s.emptyReason.startsWith("unsafe_setting:")
            ? s.emptyReason.slice("unsafe_setting:".length)
            : "";
          const reason = setting
            ? t`Incompatible setting ${setting}`
            : (seedReasons[s.emptyReason] ?? t`Backup unavailable`);
          return (
            <div
              className="preview-card-fact"
              key={s.emptyReason === "external_database" ? `link/${s.service}` : s.service}
            >
              <dt>
                <Trans>Database</Trans> · <code className="code-sm">{s.service}</code>
              </dt>
              <dd title={s.backupId || undefined}>
                {s.pending
                  ? t`Restoring backup`
                  : s.backupId && s.takenAt
                    ? t`${preview.sourceEnvironmentName} backup · ${age}`
                    : t`Empty · ${reason}`}
                {s.emptyReason === "update_agent" && server ? (
                  <Link to="/servers/$serverId/updates" params={{ serverId: server }}>
                    <Trans>Server updates</Trans>
                  </Link>
                ) : null}
              </dd>
            </div>
          );
        })}

        {preview.state === PreviewState.ACTIVE ||
        preview.asleep ||
        preview.sleepReason ||
        preview.lastRequest ||
        sleepsAt ? (
          <div className="preview-card-fact">
            <dt>
              <Trans>Last activity</Trans>
            </dt>
            <dd>
              <span>
                {preview.lastRequest ? time.ago(timestampDate(preview.lastRequest), Date.now()) : t`No requests yet`}
              </span>
              <span className="preview-card-meta">{activity()}</span>
              {overBudget && onEditRules ? (
                <Button size="sm" variant="secondary" onClick={onEditRules}>
                  <Trans>Edit rules</Trans>
                </Button>
              ) : null}
            </dd>
          </div>
        ) : null}

        <div className="preview-card-fact">
          <dt>
            <Trans>Closes</Trans>
          </dt>
          <dd>
            <span>{preview.pullRequest > 0 ? <Trans>On merge</Trans> : expires || <Trans>On expiry</Trans>}</span>
            {preview.pullRequest > 0 && expires ? <span className="preview-card-meta">{t`Or ${expires}`}</span> : null}
          </dd>
        </div>
      </dl>

      {preview.waitingReason ? <div className="preview-card-waiting">{preview.waitingReason}</div> : null}
    </article>
  );
}

function PreviewRulesPanel({
  policy,
  activeCount,
  canEdit,
  onEdit,
}: {
  policy: PreviewPolicy;
  activeCount: number;
  canEdit: boolean;
  onEdit: () => void;
}) {
  const sleepLabel = useSleepAfterLabel();
  const { t } = useLingui();
  const limit = policy.maxPreviews || 5;
  const ttl = policy.ttlDays || 7;
  const slots = Array.from({ length: Math.min(limit, 20) }, (_, i) => ({
    id: `slot-${i + 1}`,
    used: i < activeCount,
  }));

  return (
    <section className="dw-panel" aria-labelledby="preview-rules-title">
      <div className="dw-panel-head">
        <h2 id="preview-rules-title" className="dw-panel-title">
          <Trans>Preview rules</Trans>
        </h2>
        {canEdit ? (
          <Button size="sm" variant="ghost" onClick={onEdit}>
            <Trans>Edit</Trans>
          </Button>
        ) : null}
      </div>
      <div className="dw-panel-body">
        <dl className="preview-rules-list">
          <dt>
            <Trans>Create for</Trans>
          </dt>
          <dd>
            {policy.repositoryId > 0n ? (
              policy.selection === PreviewSelection.LABEL && policy.label ? (
                <span className="preview-rules-inline">
                  <Trans>Pull requests labeled</Trans>
                  <Tag icon="pin">{policy.label}</Tag>
                </span>
              ) : (
                <span>
                  {policy.includeDrafts ? (
                    <Trans>Every pull request, including drafts</Trans>
                  ) : (
                    <Trans>Every open pull request</Trans>
                  )}
                </span>
              )
            ) : (
              <span>
                <Trans>Branches opened by hand</Trans>
              </span>
            )}
          </dd>
          {policy.repositoryName ? (
            <>
              <dt>
                <Trans>Repository</Trans>
              </dt>
              <dd>
                <code className="code-sm">{policy.repositoryName}</code>
              </dd>
            </>
          ) : null}
          <dt>
            <Trans>Database seed</Trans>
          </dt>
          <dd>{policy.seed ? t`Newest eligible backup · ${policy.seedLimitGib || 2} GiB limit` : t`None`}</dd>
          <dt>
            <Trans>Limit</Trans>
          </dt>
          <dd>
            <span>{t`At most ${limit} at a time`}</span>
            <span
              aria-hidden="true"
              className="preview-slots-bar"
              style={{ gridTemplateColumns: `repeat(${slots.length}, 1fr)` }}
            >
              {slots.map((slot) => (
                <span key={slot.id} className={slot.used ? "preview-slot preview-slot-used" : "preview-slot"} />
              ))}
            </span>
            <span className="preview-card-meta">
              {t`${activeCount} in use. Newer pull requests wait for a free slot.`}
            </span>
          </dd>
          <dt>
            <Trans>Sleep after</Trans>
          </dt>
          <dd>{sleepLabel(policy.sleepAfter)}</dd>
          <dt>
            <Trans>Memory per server</Trans>
          </dt>
          <dd>{policy.memoryGib || 4} GiB</dd>
          {policy.zone ? (
            <>
              <dt>
                <Trans>Domain</Trans>
              </dt>
              <dd>
                <span>
                  <code className="code-sm">*.{policy.zone}</code>
                </span>
              </dd>
            </>
          ) : null}
          <dt>
            <Trans>Close</Trans>
          </dt>
          <dd>
            <span>{t`On merge or close, or after ${ttl} days.`}</span>
          </dd>
        </dl>
      </div>
    </section>
  );
}

function RecentlyClosedPanel({ previews }: { previews: readonly Preview[] }) {
  const { t, i18n } = useLingui();
  const recent = previews.slice(0, 8);

  const reasonWord = (p: Preview) => {
    switch (p.closeReason) {
      case "merged":
        return t`Merged`;
      case "expired":
        return t`Expired`;
      case "reopened":
        return t`Reopened`;
      case "unlabeled":
        return t`Unlabeled`;
      case "capabilities_changed":
        return t`Replaced`;
      default:
        return t`Closed`;
    }
  };

  return (
    <section className="dw-panel" aria-labelledby="preview-closed-title">
      <div className="dw-panel-head">
        <h2 id="preview-closed-title" className="dw-panel-title">
          <Trans>Recently closed</Trans>
        </h2>
        <span className="preview-card-meta">
          <Trans>Storage deleted</Trans>
        </span>
      </div>
      <ul className="preview-closed-list">
        {recent.map((p) => {
          const when = p.closedAt ? formatDay(timestampDate(p.closedAt), i18n.locale) : "";
          return (
            <li key={p.id} className="preview-closed-item">
              <span className="preview-card-number">
                {p.pullRequest > 0 ? `#${p.pullRequest}` : `g${p.generation}`}
              </span>
              <span className="preview-closed-title">{p.pullRequestTitle || p.branch}</span>
              <span className="preview-closed-when">{when ? `${reasonWord(p)} ${when}` : reasonWord(p)}</span>
            </li>
          );
        })}
      </ul>
    </section>
  );
}

function OpenBranchSheet({
  projectId,
  environmentId,
  onPlanned,
  onClose,
}: {
  projectId: string;
  environmentId: string;
  onPlanned: (changeId: string) => void;
  onClose: () => void;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const [branch, setBranch] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const submit = async () => {
    const trimmed = branch.trim();
    if (!trimmed) {
      setError(t`Name the Git branch to preview, such as feature/login.`);
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const client = createClient(PreviewService, transport);
      const res = await client.openPreview({
        project: projectId,
        environment: environmentId,
        branch: trimmed,
      });
      if (res.change?.id) {
        onPlanned(res.change.id);
      } else {
        onClose();
      }
    } catch (err) {
      setError(sentence(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Sheet
      open
      onClose={onClose}
      title={t`Preview a branch`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" icon="branch" loading={busy} onClick={() => void submit()}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <div className="preview-approve-body">
        {error ? (
          <Callout tone="critical" title={t`Can't open preview`}>
            {error}
          </Callout>
        ) : null}
        <TextField
          label={t`Branch`}
          placeholder="feature/login"
          value={branch}
          onChange={(e) => setBranch(e.target.value)}
          hint={t`Resolved once to its commit and pinned across retries.`}
        />
      </div>
    </Sheet>
  );
}
