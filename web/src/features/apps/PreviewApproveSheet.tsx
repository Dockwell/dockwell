// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { type Preview, PreviewService, StepUpAction } from "@dockwell/api";
import { Button, Callout, Sheet, Switch, Tag } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { sentence } from "../../lib/errors";
import { withStepUpIfAsked } from "../auth/stepUp";
import { shortCommit } from "./Build";

/**
 * Approval sheet for one exact pull request preview commit (ADR 0139, sections 7 & 8).
 * Shows the commit, changed files, pusher, and capabilities with their defaults
 * (deploy on; shared values and seed off by default, and absent
 * for fork pull requests). Every fork commit requires a fresh passkey assertion.
 */
export function PreviewApproveSheet({
  preview,
  seedEnabled,
  sharedValueCount = 0,
  onApproved,
  onClose,
}: {
  preview: Preview;
  seedEnabled: boolean;
  sharedValueCount?: number;
  onApproved: (msg: { title: string; description: string }) => void;
  onClose: () => void;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // ADR 0139: shared-values is always off by default on the approval sheet.
  const [sharedValues, setSharedValues] = useState(false);
  const [seed, setSeed] = useState(false);

  const commit = preview.headCommit || preview.commit;
  const pusher = preview.headPushedBy || preview.pullRequestAuthor;
  const isFork = preview.fork;
  const heading =
    preview.pullRequest > 0 ? t`Approve pull request #${preview.pullRequest}` : t`Approve preview ${preview.branch}`;

  // When a running generation already has a different capability set than what
  // is selected here, approving will start a fresh generation (ADR 0139, section 7).
  const capabilities = !isFork && sharedValues ? ["deploy", "shared-values"] : ["deploy"];
  if (!isFork && seedEnabled && seed) capabilities.push("seed");
  const currentCaps = [...(preview.capabilities.length > 0 ? preview.capabilities : ["deploy"])].sort().join(",");
  const selectedCaps = [...capabilities].sort().join(",");
  const liveSharedWithoutToggle =
    !isFork && preview.commit !== "" && preview.capabilities.includes("shared-values") && !sharedValues;
  const startsNewGeneration = preview.commit !== "" && currentCaps !== selectedCaps;

  const submit = async () => {
    setBusy(true);
    setError(null);
    try {
      const client = createClient(PreviewService, transport);
      const target = `${preview.id}:${commit}`;
      await withStepUpIfAsked(transport, StepUpAction.APPROVE_FORK_PREVIEW, target, (proof) =>
        client.approvePreview({
          id: preview.id,
          project: preview.projectId,
          commit,
          capabilities,
          proof,
        }),
      );
      onApproved({
        title: t`Approved ${shortCommit(commit)}`,
        description:
          preview.pullRequest > 0
            ? t`Deploying pull request #${preview.pullRequest}.`
            : t`Deploying preview ${preview.branch}.`,
      });
      onClose();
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
      title={heading}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" icon={isFork ? "key" : "deploy"} loading={busy} onClick={() => void submit()}>
            {isFork ? <Trans>Approve with passkey</Trans> : <Trans>Approve</Trans>}
          </Button>
        </>
      }
    >
      <div className="preview-approve-body">
        {error ? (
          <Callout tone="critical" title={t`Can't approve this commit`}>
            {error}
          </Callout>
        ) : null}

        <dl className="preview-approve-facts">
          {preview.pullRequestTitle ? (
            <>
              <dt>
                <Trans>Pull request</Trans>
              </dt>
              <dd>{preview.pullRequestTitle}</dd>
            </>
          ) : null}
          <dt>
            <Trans>Branch</Trans>
          </dt>
          <dd className="preview-rules-inline">
            <code className="code-sm">{preview.branch}</code>
            {isFork ? <Tag>{t`Fork`}</Tag> : null}
          </dd>
          <dt>
            <Trans>Commit</Trans>
          </dt>
          <dd>
            <code className="code-sm">{commit}</code>
          </dd>
          {pusher ? (
            <>
              <dt>
                <Trans>Pushed by</Trans>
              </dt>
              <dd>{pusher}</dd>
            </>
          ) : null}
        </dl>

        {preview.changedFiles.length > 0 ? (
          <div className="preview-approve-files">
            <span className="dw-text-label">
              <Trans>Changed files ({preview.changedFiles.length})</Trans>
            </span>
            <ul className="preview-approve-files-list" aria-label={t`Changed files`}>
              {preview.changedFiles.map((file) => (
                <li key={file}>{file}</li>
              ))}
            </ul>
          </div>
        ) : null}

        <div className="preview-approve-caps">
          <span className="dw-text-label">
            <Trans>Capabilities</Trans>
          </span>
          <div className="preview-cap-row">
            <div className="preview-cap-text">
              <span className="preview-cap-name">
                <Trans>Deploy</Trans>
              </span>
              <span className="preview-cap-desc">
                <Trans>Build and run this exact commit in an isolated preview environment.</Trans>
              </span>
            </div>
            <Switch checked disabled aria-label={t`Deploy`} />
          </div>
          {!isFork ? (
            <div className="preview-cap-row">
              <div className="preview-cap-text">
                <span className="preview-cap-name">
                  <Trans>Shared values</Trans>
                </span>
                <span className="preview-cap-desc">
                  {sharedValueCount === 1
                    ? t`Include 1 value marked shared with previews from the source environment.`
                    : sharedValueCount > 1
                      ? t`Include ${sharedValueCount} values marked shared with previews from the source environment.`
                      : t`Include variables, secrets, and connections marked shared with previews.`}
                </span>
              </div>
              <Switch checked={sharedValues} onChange={setSharedValues} disabled={busy} aria-label={t`Shared values`} />
            </div>
          ) : null}
          {!isFork && seedEnabled ? (
            <div className="preview-cap-row">
              <div className="preview-cap-text">
                <span className="preview-cap-name">
                  <Trans>Database seed</Trans>
                </span>
                <span className="preview-cap-desc">
                  <Trans>Allow this commit to read data from an eligible backup.</Trans>
                </span>
              </div>
              <Switch checked={seed} onChange={setSeed} disabled={busy} aria-label={t`Database seed`} />
            </div>
          ) : null}
        </div>

        {liveSharedWithoutToggle ? (
          <p className="preview-approve-note">
            <Trans>Approving without shared values starts the new commit without shared values.</Trans>
          </p>
        ) : null}

        {startsNewGeneration ? (
          <p className="preview-approve-note">
            <Trans>Changing capabilities starts a new generation with fresh storage and tears down the old one.</Trans>
          </p>
        ) : null}

        {isFork ? (
          <p className="preview-approve-note">
            <Trans>Every fork commit needs a passkey before it deploys.</Trans>
          </p>
        ) : null}
      </div>
    </Sheet>
  );
}
