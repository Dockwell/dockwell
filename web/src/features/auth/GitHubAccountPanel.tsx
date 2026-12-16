// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { PreviewService } from "@dockwell/api";
import { BrandMark, Button, ButtonLink, Callout, Loading, Panel, Skeleton, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useNavigate } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";

import { sentence } from "../../lib/errors";
import { formatDay } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { Page } from "../shell/Page";

/**
 * Profile · GitHub account panel (ADR 0139, section 8). Links the signed-in
 * user's Dockwell account to their verified numeric GitHub user ID via the
 * connected GitHub App so their same-repository pull requests deploy without
 * manual approval.
 */
export function GitHubAccountPanel() {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const query = useQuery(PreviewService.method.getGitHubAccount, {});
  const [busy, setBusy] = useState<"link" | "unlink" | null>(null);
  const [problem, setProblem] = useState<string | null>(null);

  const identity = query.data?.identity;
  const linkingAvailable = Boolean(query.data?.linkingAvailable);
  const unavailableReason = query.data?.unavailableReason ?? "";
  const appSettingsUrl = query.data?.appSettingsUrl ?? "";

  const startLink = async () => {
    setBusy("link");
    setProblem(null);
    try {
      const client = createClient(PreviewService, transport);
      const res = await client.linkGitHubAccount({});
      if (res.authorizeUrl) {
        window.location.assign(res.authorizeUrl);
        return;
      }
      setProblem(t`GitHub did not return an authorization link. Try again.`);
    } catch (err) {
      setProblem(sentence(err));
    } finally {
      setBusy(null);
    }
  };

  const unlink = async () => {
    setBusy("unlink");
    setProblem(null);
    try {
      const client = createClient(PreviewService, transport);
      await client.unlinkGitHubAccount({});
      await query.refetch();
    } catch (err) {
      setProblem(sentence(err));
    } finally {
      setBusy(null);
    }
  };

  return (
    <Panel
      title="GitHub"
      actions={
        identity ? (
          <Button size="sm" variant="ghost" loading={busy === "unlink"} onClick={() => void unlink()}>
            <Trans>Unlink</Trans>
          </Button>
        ) : linkingAvailable ? (
          <Button size="sm" variant="secondary" loading={busy === "link"} onClick={() => void startLink()}>
            <Trans>Link GitHub account</Trans>
          </Button>
        ) : null
      }
    >
      {query.isPending ? (
        <Skeleton width="70%" height={16} />
      ) : query.error ? (
        <Callout tone="critical" title={t`Can't check your GitHub link`}>
          {sentence(query.error)}
        </Callout>
      ) : (
        <div className="profile-github-body">
          {problem ? (
            <Callout tone="critical" title={t`GitHub account link failed`}>
              {problem}
            </Callout>
          ) : null}

          {identity ? (
            <div className="profile-github-linked">
              <div className="profile-github-who">
                <BrandMark brand="github" />
                <div>
                  <div className="dw-text-body-strong">@{identity.githubLogin}</div>
                  <div className="settings-meta">
                    {identity.linkedAt
                      ? t`Linked ${formatDay(timestampDate(identity.linkedAt), i18n.locale)} · ID ${String(identity.githubUserId)}`
                      : t`ID ${String(identity.githubUserId)}`}
                  </div>
                </div>
              </div>
              <StatusBadge status="healthy" label={t`Linked`} />
            </div>
          ) : linkingAvailable ? (
            <p className="settings-meta profile-github-copy">
              <Trans>
                Link your GitHub account so pull requests you push to the same repository deploy previews without
                approval.
              </Trans>
            </p>
          ) : (
            <div className="profile-github-unavail">
              <p className="settings-meta profile-github-copy">
                {unavailableReason ||
                  t`Connect a GitHub App with user authorization enabled before linking a GitHub account.`}
              </p>
              {appSettingsUrl ? (
                <ButtonLink
                  size="sm"
                  variant="ghost"
                  icon="external"
                  href={appSettingsUrl}
                  target="_blank"
                  rel="noreferrer"
                >
                  <Trans>Open GitHub App settings</Trans>
                </ButtonLink>
              ) : (
                <RouterButtonLink to="/settings/integrations" size="sm" variant="ghost">
                  <Trans>Go to Integrations</Trans>
                </RouterButtonLink>
              )}
            </div>
          )}
        </div>
      )}
    </Panel>
  );
}

/**
 * Callback page for `/profile/github/linked` after GitHub App user
 * authorization redirects back with `code` and `state` (ADR 0139, section 6).
 */
export function GitHubAccountLinked({ code, state }: { code: string; state: string }) {
  const { t } = useLingui();
  const transport = useTransport();
  const navigate = useNavigate();
  const [error, setError] = useState<string | null>(null);
  const started = useRef(false);

  useEffect(() => {
    if (started.current) return;
    started.current = true;
    if (!code || !state) {
      setError(t`GitHub did not return an authorization code. Start linking again from your profile.`);
      return;
    }
    const client = createClient(PreviewService, transport);
    void client
      .linkGitHubAccount({ code, state })
      .then(() => navigate({ to: "/profile", replace: true }))
      .catch((err) => {
        setError(sentence(err));
      });
  }, [code, state, transport, navigate, t]);

  return (
    <Page width="narrow" title={t`Linking GitHub account`} back="/settings">
      {error ? (
        <Callout
          tone="critical"
          title={t`Couldn't link your GitHub account`}
          actions={
            <RouterButtonLink to="/profile" size="sm" variant="secondary">
              <Trans>Back to profile</Trans>
            </RouterButtonLink>
          }
        >
          {error}
        </Callout>
      ) : (
        <Loading label={t`Verifying your GitHub account`}>
          <p className="settings-meta">
            <Trans>Confirming your GitHub account with Dockwell…</Trans>
          </p>
        </Loading>
      )}
    </Page>
  );
}
