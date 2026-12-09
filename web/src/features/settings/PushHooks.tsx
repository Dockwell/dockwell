// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { GitHookOutcome, GitHookService, type GitLabHookStatus } from "@dockwell/api";
import { Button, ButtonLink, Sheet } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { type ReactNode, useEffect, useState } from "react";
import { reasonOf, sentence } from "../../lib/errors";
import { formatClock } from "../../lib/format";
import { useTimeWords } from "../../lib/time";
import { useEventsHub } from "../activity/EventsHub";
import { useMay } from "../auth/may";
import { useGitHookReview } from "../changes/GitHookReview";
import { useAgoNow } from "../servers/useFleet";

import "./PushHooks.css";

export function usePushHookWords() {
  const { t } = useLingui();
  return (reason: string) => {
    switch (reason) {
      case "gitlab_hook_scope":
        return t`The GitLab token lacks api scope. Update the connection in Integrations.`;
      case "gitlab_hook_permission":
      case "gitlab_hook_missing":
        return t`GitLab refused access to the project webhook. Give the connection token Maintainer access and api scope.`;
      case "gitlab_hook_connection":
        return t`The connection no longer reaches this repository. Restore access in Integrations.`;
      case "gitlab_hook_unreachable":
        return t`GitLab didn't answer. Check the connection in Integrations.`;
      case "gitlab_hook_rejected":
        return t`GitLab refused the webhook settings. Check that GitLab can reach the panel's HTTPS address.`;
      case "gitlab_hook_overlap_ended":
        return t`The rotation window ended before GitLab confirmed the secret. Retry the webhook change.`;
      case "gitlab_hook_test_unavailable":
        return t`GitLab's test endpoint is unavailable. Send a push to check the hook.`;
      case "gitlab_hook_test_limited":
        return t`GitLab limited webhook requests. Wait a moment and try again.`;
      default:
        return "";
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
  actions,
}: {
  hook: GitLabHookStatus;
  canTest: boolean;
  onTest: () => void;
  onManualSetup?: () => void;
  actions?: ReactNode;
}) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const time = useTimeWords();
  const reasonWords = usePushHookWords();
  const may = useMay();
  const canMaintain = canTest && may(GitHookService.method.maintainGitLabHook).allowed;
  const edit = useGitHookReview();
  const failedRemoval = hook.failed && hook.removing;
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState("");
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
  const reason = reasonWords(hook.reason);
  const retryUntil = hook.retryUntil ? formatClock(timestampDate(hook.retryUntil), i18n.locale) : "";
  const manualSetup = hook.failed && !hook.held && !hook.removing && !hook.rotating && onManualSetup;
  let state = t`No pushes yet`;
  if (hook.held) state = t`GitLab webhook on hold until you resume it`;
  else if (hook.failed) {
    if (hook.removing) state = t`GitLab webhook removal failed`;
    else if (hook.rotating) state = t`GitLab hasn't confirmed the new secret`;
    else state = t`GitLab webhook registration failed`;
  } else if (hook.removing) state = t`Removing the GitLab webhook`;
  else if (hook.rotating) state = t`Updating the secret in GitLab`;
  else if (!hook.registered) state = t`Registering the GitLab webhook`;
  else if (received && delivery !== refused) {
    if (failed) state = t`Last push deployed nothing ${ago}`;
    else if (ignored) state = t`Last delivery ignored ${ago}`;
    else state = t`Last delivery accepted ${ago}`;
  }
  const refusedAt = refused?.time ? timestampDate(refused.time) : undefined;
  const refusedAgo = refusedAt ? time.ago(refusedAt, now) : "";
  const manage = (action: "resume" | "retry" | "forget") => void edit.open({ action, id: hook.hookId }, onTest);
  const test = async () => {
    setBusy(true);
    setProblem("");
    setSent(undefined);
    try {
      await createClient(GitHookService, transport).testGitHook({ id: hook.serviceId });
      setConfirm(false);
      setSent({ previous: delivery?.deliveryId, until: Date.now() + 12_000 });
      onTest();
    } catch (err) {
      setProblem(reasonWords(reasonOf(err)) || sentence(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="push-hook-status">
      <div className="push-hook-state">
        {delivery?.changeId && hook.registered ? (
          <Link to="/changes/$changeId" params={{ changeId: delivery.changeId }} className="app-panel-link">
            {state}
          </Link>
        ) : (
          <span>{state}</span>
        )}
        {delivery?.ref ? <code>{delivery.ref}</code> : null}
      </div>
      <div className="push-hook-state">
        {hook.held && canMaintain ? (
          <Button size="sm" variant="secondary" onClick={() => manage("resume")}>{t`Resume webhook`}</Button>
        ) : null}
        {manualSetup ? (
          <Button size="sm" variant="secondary" onClick={manualSetup}>{t`Set it up by hand`}</Button>
        ) : !hook.held && hook.failed && !failedRemoval && canMaintain ? (
          <Button size="sm" variant="secondary" onClick={() => manage("retry")}>{t`Try again`}</Button>
        ) : null}
        {!hook.held && failedRemoval && canMaintain ? (
          <>
            {hook.projectUrl ? (
              <ButtonLink
                size="sm"
                href={hook.projectUrl}
                target="_blank"
                rel="noreferrer"
              >{t`Remove it in GitLab`}</ButtonLink>
            ) : null}
            <Button size="sm" variant="ghost" onClick={() => manage("forget")}>{t`Forget`}</Button>
          </>
        ) : null}
        {hook.registered && canTest ? (
          <Button
            size="sm"
            variant="secondary"
            loading={busy}
            onClick={() => {
              setProblem("");
              setConfirm(true);
            }}
          >
            {t`Send a test`}
          </Button>
        ) : null}
        {actions}
      </div>
      {hook.held && (hook.inSync || hook.confirmedSecretActive) ? (
        <p>{t`Pushes can still deploy with the confirmed secret.`}</p>
      ) : null}
      {hook.reason && !hook.held ? (
        <p className="push-hook-reason">
          {hook.removing
            ? t`Dockwell has stopped accepting pushes. The webhook may still be on GitLab.`
            : hook.rotating
              ? t`The last confirmed secret stays active.`
              : t`Pushes can't deploy through GitLab until the webhook is registered.`}{" "}
          {hook.failed ? (
            <>
              {reason} {t`Dockwell stopped retrying.`}
            </>
          ) : (
            <>
              {hook.reason === "gitlab_hook_unreachable" ? t`GitLab didn't answer.` : reason}{" "}
              {retryUntil ? t`Dockwell tries again until about ${retryUntil}.` : t`Dockwell tries again automatically.`}
            </>
          )}
        </p>
      ) : null}
      {delivery?.detail && (failed || ignored) ? <p className="push-hook-reason">{delivery.detail}</p> : null}
      {refused ? (
        <p className="push-hook-reason">
          {t`Last delivery refused ${refusedAgo}`}.{" "}
          {hook.rotating
            ? t`Dockwell ignored the push.`
            : t`The secret didn't match. Dockwell ignored the push. Check the webhook settings.`}
        </p>
      ) : null}
      {edit.problem ? (
        <p className="push-hook-reason" role="alert">
          {edit.problem}
        </p>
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
              <Button variant="secondary" disabled={busy} onClick={() => setConfirm(false)}>{t`Cancel`}</Button>
              <Button loading={busy} onClick={() => void test()}>{t`Send test push`}</Button>
            </>
          }
        >
          <p>{t`GitLab sends a sample push. If it matches the app's branch, Dockwell deploys the newest commit or waits for approval.`}</p>
          {problem ? (
            <p role="alert" className="push-hook-reason">
              {problem}
            </p>
          ) : null}
        </Sheet>
      ) : null}
      {problem && !confirm ? (
        <p role="alert" className="push-hook-reason">
          {problem}
        </p>
      ) : null}
      {sent ? <p role="status">{t`GitLab accepted the test request.`}</p> : null}
    </div>
  );
}
