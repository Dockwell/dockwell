// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type GitHook, type GitHookPlan, GitHookService, Role, StepUpAction } from "@dockwell/api";
import { Button, Callout, cx, Icon, Sheet } from "@dockwell/ui";
import type { I18n } from "@lingui/core";
import { msg } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { sentence } from "../../lib/errors";
import { gitHookSummaryText, summaryInWords } from "../activity/summaries";
import { summaryMessageText } from "../activity/summaryMessage";
import { useAuthError } from "../auth/messages";
import { withStepUpIfAsked } from "../auth/stepUp";
import { RefLink } from "../shell/RefLink";
import "./GitHookReview.css";

type HookEdit =
  | { action: "create" | "manual"; id: string; manual?: boolean }
  | { action: "rotate" | "delete"; id: string }
  | { action: "role"; id: string; role: Role }
  | { action: "resume_all" }
  | { action: "resume" | "retry" | "forget"; id: string };

interface HookResult {
  plan?: GitHookPlan;
  hook?: GitHook;
  secret?: string;
}

export function gitHookResumeEffect(action: string, project: string, i18n: I18n): string {
  switch (action) {
    case "keep":
      return i18n._(msg`Lift the hold in Dockwell and keep the existing webhook in GitLab.`);
    case "remove":
      return i18n._(msg`Remove the webhook from GitLab.`);
    case "rotate":
      return i18n._(
        msg`Send this control plane's pending secret to GitLab. Another control plane using the old secret will stop accepting pushes.`,
      );
    default:
      return i18n._(
        msg`Dockwell registers the webhook on ${project} in GitLab, or replaces the secret on the one already there. A control plane still using the old secret will stop accepting pushes.`,
      );
  }
}

function resumeActionMeta(
  action: string,
  i18n: I18n,
): {
  symbol: string;
  tone: "add" | "change" | "remove" | "keep";
  label: string;
} {
  switch (action) {
    case "keep":
      return { symbol: "·", tone: "keep", label: i18n._(msg`Keep`) };
    case "remove":
      return { symbol: "−", tone: "remove", label: i18n._(msg`Remove`) };
    case "rotate":
      return { symbol: "~", tone: "change", label: i18n._(msg`Rotate secret`) };
    default:
      return { symbol: "+", tone: "add", label: i18n._(msg`Register`) };
  }
}

function gitHookPlanTitle(plan: GitHookPlan, action: HookEdit["action"], i18n: I18n): string {
  const fromMessage = plan.summaryMessage ? summaryMessageText(plan.summaryMessage, "", i18n) : "";
  if (fromMessage) return fromMessage;
  const fromSummary = summaryInWords(plan.summary, i18n);
  if (fromSummary) return fromSummary;
  if (action === "resume_all") return gitHookSummaryText("resume_all", "", i18n) ?? plan.summary;
  return plan.summary;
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
    if (edit.action === "resume_all") return hooks.resumeGitLabHooks({ planOnly: !planId, planId });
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
  const reviewedEdit = review?.edit;
  const [action, mode] = effect?.names ?? [];
  const resumes = review?.plan.resumes ?? [];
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
      className="git-hook-review-sheet"
      title={gitHookPlanTitle(review.plan, review.edit.action, i18n)}
      onClose={cancel}
      footer={
        <>
          <span className="dw-sheet-note">
            <Icon name="commit" size={14} />
            <Trans>Nothing changes until you apply the plan</Trans>
          </span>
          <Button variant="ghost" disabled={busy} onClick={cancel}>{t`Cancel`}</Button>
          <Button variant="primary" loading={busy} onClick={() => void apply()}>{t`Apply plan`}</Button>
        </>
      }
    >
      <div className="git-hook-review-body">
        {review.plan.connection && resumes.length === 0 ? (
          <p className="git-hook-review-conn">
            <Trans>
              Connection <code>{review.plan.connection}</code>
            </Trans>
          </p>
        ) : null}
        {detail && resumes.length === 0 ? <p>{detail}</p> : null}
        {resumes.length > 0 ? (
          <ul className="git-hook-resume-list">
            {resumes.map((item) => {
              const meta = resumeActionMeta(item.action, i18n);
              return (
                <li key={item.hookId} className={cx("git-hook-resume-item", `is-${meta.tone}`)}>
                  <div className="git-hook-resume-head">
                    <span className={cx("git-hook-resume-sym", `is-${meta.tone}`)} aria-hidden="true">
                      {meta.symbol}
                    </span>
                    <div className="git-hook-resume-project">
                      <code className="git-hook-resume-path">{item.project}</code>
                      {item.serviceId && !item.serviceRemoved ? (
                        <RefLink kind="app" id={item.serviceId}>
                          {item.serviceName || item.serviceId}
                        </RefLink>
                      ) : item.serviceName ? (
                        <span className="git-hook-resume-removed">{t`${item.serviceName}, removed`}</span>
                      ) : null}
                    </div>
                    <span className={cx("git-hook-resume-tag", `is-${meta.tone}`)}>{meta.label}</span>
                  </div>
                  <div className="git-hook-resume-body">
                    <span className="git-hook-resume-conn">
                      <Trans>
                        Connection <code>{item.connection}</code>
                      </Trans>
                    </span>
                    <p className="git-hook-resume-effect">{gitHookResumeEffect(item.action, item.project, i18n)}</p>
                  </div>
                </li>
              );
            })}
          </ul>
        ) : null}
        {managed && reviewedEdit?.action === "create" ? (
          <Button
            variant="ghost"
            disabled={busy}
            onClick={() => {
              discard(review.plan.id);
              setReview(undefined);
              void open({ action: "create", id: reviewedEdit.id, manual: true }, review.done);
            }}
          >{t`Set it up by hand`}</Button>
        ) : null}
        {problem ? <Callout tone="critical" title={problem} /> : null}
      </div>
    </Sheet>
  ) : null;
  return { open, busy, problem: review ? "" : problem, sheet };
}
