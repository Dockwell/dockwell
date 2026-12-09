// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type GitHook, type GitHookPlan, GitHookService, Role, StepUpAction } from "@dockwell/api";
import { Button, Callout, Sheet } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { sentence } from "../../lib/errors";
import { summaryMessageText } from "../activity/summaryMessage";
import { useAuthError } from "../auth/messages";
import { withStepUpIfAsked } from "../auth/stepUp";

type HookEdit =
  | { action: "create" | "manual"; id: string; manual?: boolean }
  | { action: "rotate" | "delete"; id: string }
  | { action: "role"; id: string; role: Role }
  | { action: "resume" | "retry" | "forget"; id: string };

interface HookResult {
  plan?: GitHookPlan;
  hook?: GitHook;
  secret?: string;
}

export function useGitHookReview() {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const explain = useAuthError();
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState("");
  const [review, setReview] = useState<{
    plan: GitHookPlan;
    edit: HookEdit;
    done: (result: HookResult) => void;
  }>();

  const call = async (edit: HookEdit, planId?: string): Promise<HookResult> => {
    const hooks = createClient(GitHookService, transport);
    const { action, id } = edit;
    const fields = { id, planOnly: !planId, planId };
    const confirm = <R extends HookResult>(step: StepUpAction, send: (proof: string) => Promise<R>) =>
      planId ? withStepUpIfAsked(transport, step, id, send) : send("");
    switch (action) {
      case "create":
      case "manual":
        return confirm(StepUpAction.CREATE_GIT_HOOK, (proof) =>
          hooks.createGitHook({ ...fields, proof, manual: edit.manual, replaceManaged: action === "manual" }),
        );
      case "rotate":
        return confirm(StepUpAction.ROTATE_GIT_HOOK, (proof) => hooks.rotateGitHookSecret({ ...fields, proof }));
      case "delete":
        return hooks.deleteGitHook(fields);
      case "role":
        return edit.role === Role.ADMIN
          ? confirm(StepUpAction.WIDEN_GIT_HOOK, (proof) => hooks.setGitHookRole({ ...fields, role: edit.role, proof }))
          : hooks.setGitHookRole({ ...fields, role: edit.role });
      default:
        return hooks.maintainGitLabHook({ hookId: id, action, planId, planOnly: !planId });
    }
  };

  const open = async (edit: HookEdit, done: (result: HookResult) => void) => {
    setBusy(true);
    setProblem("");
    try {
      const { plan } = await call(edit);
      if (plan) setReview({ edit, plan, done });
      else setProblem(t`Dockwell couldn't read the webhook plan. Review it again.`);
    } catch (err) {
      setProblem(explain(err) || sentence(err));
    } finally {
      setBusy(false);
    }
  };

  const discard = (id: string) => {
    void createClient(ChangeService, transport)
      .discardChange({ id })
      .catch(() => {});
  };

  const cancel = () => {
    if (busy || !review) return;
    discard(review.plan.id);
    setReview(undefined);
    setProblem("");
  };

  const apply = async () => {
    if (!review) return;
    setBusy(true);
    setProblem("");
    try {
      const result = await call(review.edit, review.plan.id);
      setReview(undefined);
      review.done(result);
    } catch (err) {
      setProblem(explain(err) || sentence(err));
    } finally {
      setBusy(false);
    }
  };

  const effect = review?.plan.effect;
  const [action, mode] = effect?.names ?? [];
  const managed = mode === "gitlab";
  let detail = effect?.message;
  switch (action) {
    case "create":
      detail = managed
        ? t`Dockwell registers a GitLab webhook with SSL verification.`
        : t`Pushes to the app's branch can plan a deploy.`;
      break;
    case "rotate":
      detail = managed
        ? t`Dockwell replaces the secret on the GitLab webhook.`
        : t`The old secret stops working. Copy the new secret to the repository webhook.`;
      break;
    case "delete":
      detail = managed
        ? t`Dockwell stops accepting pushes and removes the webhook from GitLab.`
        : t`Dockwell stops accepting pushes at this hook URL.`;
      break;
    case "manual":
      detail = t`Dockwell retires the GitLab webhook and gives you a new URL and one-time secret.`;
      break;
    case "resume":
      detail = t`Dockwell resumes GitLab webhook work from this backup.`;
      break;
    case "retry":
      detail = t`Dockwell retries the GitLab webhook change.`;
      break;
    case "forget":
      detail = t`Dockwell forgets this removal. Remove the webhook in GitLab to stop deliveries there.`;
      break;
    case "role":
      detail =
        mode === "admin"
          ? t`Pushes can deploy into protected environments without waiting for approval.`
          : t`Pushes wait for approval in protected environments.`;
      break;
  }

  const sheet = review ? (
    <Sheet
      open
      title={
        review.plan.summaryMessage
          ? summaryMessageText(review.plan.summaryMessage, review.plan.summary, i18n)
          : review.plan.summary
      }
      onClose={cancel}
      footer={
        <>
          <Button variant="secondary" disabled={busy} onClick={cancel}>{t`Cancel`}</Button>
          <Button loading={busy} onClick={() => void apply()}>{t`Apply plan`}</Button>
        </>
      }
    >
      <div className="app-hook-sheet">
        {review.plan.connection ? <p>{t`Connection ${review.plan.connection}`}</p> : null}
        {detail ? <p>{detail}</p> : null}
        {managed && review.edit.action === "create" ? (
          <Button
            variant="ghost"
            disabled={busy}
            onClick={() => {
              discard(review.plan.id);
              setReview(undefined);
              void open({ action: "create", id: review.edit.id, manual: true }, review.done);
            }}
          >{t`Set it up by hand`}</Button>
        ) : null}
        {problem ? <Callout tone="critical" title={problem} /> : null}
      </div>
    </Sheet>
  ) : null;
  return { open, busy, problem: review ? "" : problem, sheet };
}
