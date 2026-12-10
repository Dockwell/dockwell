// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { GitHookOutcome, GitHookService, type GitLabHookStatus } from "@dockwell/api";
import { Button, ButtonLink, cx, Glyph, Sheet, type Status, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { type ReactNode, useEffect, useState } from "react";
import { reasonOf, sentence } from "../../lib/errors";
import { formatClock } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { useEventsHub } from "../activity/EventsHub";
import { useMay } from "../auth/may";
import { useGitHookReview } from "../changes/GitHookReview";
import { useAgoNow } from "../servers/useFleet";

import "./PushHooks.css";

interface PushHookReason {
  fact: ReactNode;
  openIntegrations?: boolean;
}

export function usePushHookReason(): (reason: string) => PushHookReason | undefined {
  return (reason: string) => {
    switch (reason) {
      case "gitlab_hook_scope":
        return {
          fact: (
            <Trans>
              The GitLab token lacks <code>api</code> scope.
            </Trans>
          ),
          openIntegrations: true,
        };
      case "gitlab_hook_permission":
      case "gitlab_hook_missing":
        return {
          fact: (
            <Trans>
              GitLab refused access to the project webhook. The token needs <code>Maintainer</code> access and{" "}
              <code>api</code> scope.
            </Trans>
          ),
          openIntegrations: true,
        };
      case "gitlab_hook_connection":
        return {
          fact: <Trans>The GitLab connection no longer reaches this repository.</Trans>,
          openIntegrations: true,
        };
      case "gitlab_hook_unreachable":
        return {
          fact: <Trans>GitLab didn't answer.</Trans>,
          openIntegrations: true,
        };
      case "gitlab_hook_rejected":
        return {
          fact: (
            <Trans>GitLab refused the webhook settings. Check that GitLab can reach the panel's HTTPS address.</Trans>
          ),
        };
      case "gitlab_hook_overlap_ended":
        return {
          fact: <Trans>The rotation window ended before GitLab confirmed the secret.</Trans>,
        };
      case "gitlab_hook_held":
        return {
          fact: <Trans>This GitLab webhook is on hold. Resume it before sending a test.</Trans>,
        };
      case "gitlab_hook_test_unavailable":
        return {
          fact: <Trans>GitLab's test endpoint is unavailable. Send a push to check the hook.</Trans>,
        };
      case "gitlab_hook_test_limited":
        return {
          fact: <Trans>GitLab limited webhook requests. Wait a moment and try again.</Trans>,
        };
      default:
        return undefined;
    }
  };
}

export function isGitLabHookPending(hook?: GitLabHookStatus) {
  return Boolean(hook && !hook.registered && !hook.held && !hook.failed);
}

export function usePushHookLive(refresh: () => unknown, appId?: string, enabled = true) {
  const hub = useEventsHub();
  useEffect(() => {
    if (!enabled) return;
    return hub.subscribe((msg) => {
      if (
        msg.snapshot ||
        msg.events.some((event) => event.action.startsWith("git_hook.") && (!appId || event.subject?.id === appId))
      )
        void refresh();
    });
  }, [hub, refresh, appId, enabled]);
}

/** Status from the hook receiver, with a test that goes through GitLab. */
export function GitLabPushStatus({
  hook,
  canTest,
  onTest,
  onManualSetup,
  onManageConnection,
  inIntegrations = false,
  actions,
}: {
  hook: GitLabHookStatus;
  canTest: boolean;
  onTest: () => void;
  onManualSetup?: () => void;
  onManageConnection?: () => void;
  inIntegrations?: boolean;
  actions?: ReactNode;
}) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const time = useTimeWords();
  const reasonFor = usePushHookReason();
  const may = useMay();
  const canMaintain = canTest && may(GitHookService.method.maintainGitLabHook).allowed;
  const edit = useGitHookReview();
  const failedRemoval = hook.failed && hook.removing;
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<ReactNode>();
  const [sent, setSent] = useState<{ previous?: string; until: number }>();
  const delivery = hook.lastDelivery;
  useEffect(() => {
    if (!sent || delivery?.deliveryId !== sent.previous) return;
    const remaining = sent.until - Date.now();
    if (remaining <= 0) return;
    // GitLab can queue a test, and ignored pushes do not produce Activity events.
    const poll = window.setInterval(onTest, 2_000);
    const stop = window.setTimeout(() => window.clearInterval(poll), remaining);
    return () => {
      window.clearInterval(poll);
      window.clearTimeout(stop);
    };
  }, [delivery?.deliveryId, onTest, sent]);
  const received = delivery?.time ? timestampDate(delivery.time) : undefined;
  const now = useAgoNow(received);
  const ago = received ? time.ago(received, now) : "";
  const refused = hook.lastRefusal ?? (delivery?.outcome === GitHookOutcome.REFUSED ? delivery : undefined);
  const failed = delivery?.outcome === GitHookOutcome.FAILED;
  const ignored = delivery?.outcome === GitHookOutcome.IGNORED;
  const reasonInfo = hook.reason ? reasonFor(hook.reason) : undefined;
  const retryUntil = hook.retryUntil ? formatClock(timestampDate(hook.retryUntil), i18n.locale) : "";
  const manualSetup = hook.failed && !hook.held && !hook.removing && !hook.rotating && onManualSetup;
  const canSendTest = hook.registered && !hook.held && !hook.removing && canTest;
  const canRetry = !hook.held && hook.failed && !failedRemoval && canMaintain;
  const sep = i18n.locale.startsWith("zh") ? "" : " ";

  let badgeStatus: Status = "healthy";
  let state = t`Registered`;
  let meta: string | undefined = t`No pushes yet`;
  if (hook.held) {
    badgeStatus = "degraded";
    state = t`GitLab webhook on hold until you resume it`;
    meta = undefined;
  } else if (hook.failed) {
    badgeStatus = "down";
    meta = undefined;
    if (hook.removing) state = t`GitLab webhook removal failed`;
    else if (hook.rotating) state = t`GitLab hasn't confirmed the new secret`;
    else state = t`GitLab webhook registration failed`;
  } else if (hook.removing) {
    badgeStatus = "deploying";
    state = t`Removing the GitLab webhook`;
    meta = undefined;
  } else if (hook.rotating) {
    badgeStatus = "deploying";
    state = t`Updating the secret in GitLab`;
    meta = undefined;
  } else if (!hook.registered) {
    badgeStatus = "deploying";
    state = t`Registering the GitLab webhook`;
    meta = undefined;
  } else if (received && delivery !== refused) {
    meta = undefined;
    if (failed) {
      badgeStatus = "down";
      state = t`Last push deployed nothing ${ago}`;
    } else if (ignored) {
      badgeStatus = "healthy";
      state = t`Last delivery ignored ${ago}`;
    } else {
      badgeStatus = "healthy";
      state = t`Last delivery accepted ${ago}`;
    }
  }

  const refusedAt = refused?.time ? timestampDate(refused.time) : undefined;
  const refusedAgo = refusedAt ? time.ago(refusedAt, now) : "";
  const manage = (action: "resume" | "retry" | "forget") => void edit.open({ action, id: hook.hookId }, onTest);
  const test = async () => {
    setBusy(true);
    setProblem(undefined);
    setSent(undefined);
    try {
      await createClient(GitHookService, transport).testGitHook({ id: hook.serviceId });
      setConfirm(false);
      setSent({ previous: delivery?.deliveryId, until: Date.now() + 12_000 });
      onTest();
    } catch (err) {
      setProblem(reasonFor(reasonOf(err))?.fact ?? sentence(err));
    } finally {
      setBusy(false);
    }
  };

  const consequence = hook.removing
    ? t`Dockwell stopped accepting pushes, though the webhook may still be on GitLab.`
    : hook.rotating
      ? t`The last confirmed secret stays active.`
      : t`Pushes can't deploy through GitLab until the webhook is registered.`;
  const retryText = hook.failed
    ? t`Dockwell stopped retrying.`
    : retryUntil
      ? t`Dockwell tries again until about ${retryUntil}.`
      : t`Dockwell tries again automatically.`;

  const showIntegrationsAction = Boolean(
    reasonInfo?.openIntegrations && !hook.held && (onManageConnection || !inIntegrations),
  );
  const safeActions = !hook.held && !hook.removing ? actions : null;
  const hasActions = Boolean(
    (hook.held && canMaintain) ||
      canRetry ||
      manualSetup ||
      (!hook.held && failedRemoval && canMaintain) ||
      canSendTest ||
      safeActions ||
      showIntegrationsAction,
  );

  const labelNode =
    delivery?.changeId && hook.registered && !hook.held ? (
      <Link to="/changes/$changeId" params={{ changeId: delivery.changeId }} className="push-hook-link">
        {state}
      </Link>
    ) : (
      state
    );

  return (
    <div className="push-hook-status">
      <div className="push-hook-state">
        <StatusBadge className="push-hook-badge" status={badgeStatus} label={labelNode} meta={meta} labelIsState />
        {delivery?.ref ? <code>{delivery.ref}</code> : null}
      </div>
      {hook.held && (hook.inSync || hook.confirmedSecretActive) ? (
        <p>{t`Pushes can still deploy with the confirmed secret.`}</p>
      ) : null}
      {hook.reason && !hook.held ? (
        <div className={cx("push-hook-reason", hook.failed ? "is-critical" : "is-warning has-glyph")}>
          {hook.failed ? null : <Glyph shape="triangle" size={10} />}
          <span>
            {reasonInfo?.fact ? (
              <>
                {reasonInfo.fact}
                {sep}
              </>
            ) : null}
            {consequence}
            {sep}
            {retryText}
          </span>
        </div>
      ) : null}
      {hasActions ? (
        <div className="push-hook-actions">
          {hook.held && canMaintain ? (
            <Button size="sm" variant="secondary" onClick={() => manage("resume")}>{t`Resume webhook`}</Button>
          ) : null}
          {canRetry ? (
            <Button size="sm" variant="secondary" onClick={() => manage("retry")}>{t`Try again`}</Button>
          ) : null}
          {manualSetup ? (
            <Button size="sm" variant={canRetry ? "ghost" : "secondary"} onClick={manualSetup}>
              {t`Set it up by hand`}
            </Button>
          ) : null}
          {!hook.held && failedRemoval && canMaintain ? (
            <>
              {hook.projectUrl ? (
                <ButtonLink
                  size="sm"
                  variant="secondary"
                  href={hook.projectUrl}
                  target="_blank"
                  rel="noreferrer"
                >{t`Remove it in GitLab`}</ButtonLink>
              ) : null}
              <Button size="sm" variant="ghost" onClick={() => manage("forget")}>{t`Forget`}</Button>
            </>
          ) : null}
          {canSendTest ? (
            <Button
              size="sm"
              variant="secondary"
              loading={busy}
              onClick={() => {
                setProblem(undefined);
                setConfirm(true);
              }}
            >
              {t`Send a test`}
            </Button>
          ) : null}
          {safeActions}
          {showIntegrationsAction ? (
            onManageConnection ? (
              <Button size="sm" variant="ghost" onClick={onManageConnection}>
                {t`Manage connection`}
              </Button>
            ) : (
              <RouterButtonLink to="/settings/integrations" size="sm" variant="ghost">
                {t`Open Integrations`}
              </RouterButtonLink>
            )
          ) : null}
        </div>
      ) : null}
      {delivery?.detail && failed ? (
        <div className="push-hook-reason is-critical has-glyph">
          <Glyph shape="square" size={10} />
          <span>{delivery.detail}</span>
        </div>
      ) : delivery?.detail && ignored ? (
        <p className="push-hook-detail">{delivery.detail}</p>
      ) : null}
      {refused ? (
        <div className={cx("push-hook-reason has-glyph", hook.rotating ? "is-warning" : "is-critical")}>
          <Glyph shape={hook.rotating ? "triangle" : "square"} size={10} />
          <span>
            {hook.rotating ? (
              <Trans>Last delivery refused {refusedAgo}. Dockwell ignored the push while the secret updates.</Trans>
            ) : (
              <Trans>Last delivery refused {refusedAgo}. The secret didn't match, so Dockwell ignored the push.</Trans>
            )}
          </span>
        </div>
      ) : null}
      {edit.problem ? (
        <div className="push-hook-reason is-critical has-glyph" role="alert">
          <Glyph shape="square" size={10} />
          <span>{edit.problem}</span>
        </div>
      ) : null}
      {edit.sheet}
      {confirm ? (
        <Sheet
          open
          title={t`Send a test push`}
          onClose={() => {
            if (!busy) setConfirm(false);
          }}
          footer={
            <>
              <Button variant="ghost" disabled={busy} onClick={() => setConfirm(false)}>{t`Cancel`}</Button>
              <Button variant="primary" loading={busy} onClick={() => void test()}>{t`Send test push`}</Button>
            </>
          }
        >
          <div className="push-hook-test-body">
            <p>{t`GitLab sends a sample push. If it matches the app's branch, Dockwell deploys the newest commit or waits for approval.`}</p>
            {problem ? (
              <div role="alert" className="push-hook-reason is-critical has-glyph">
                <Glyph shape="square" size={10} />
                <span>{problem}</span>
              </div>
            ) : null}
          </div>
        </Sheet>
      ) : null}
      {problem && !confirm ? (
        <div role="alert" className="push-hook-reason is-critical has-glyph">
          <Glyph shape="square" size={10} />
          <span>{problem}</span>
        </div>
      ) : null}
      {sent ? <p role="status">{t`GitLab accepted the test request.`}</p> : null}
    </div>
  );
}
