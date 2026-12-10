// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  type CheckGitLabConnectionResponse,
  type GitLabConnectionInfo,
  GitLabConnectionState,
  type GitLabHookStatus,
  GitProviderService,
} from "@dockwell/api";
import { BrandMark, Button, Callout, Glyph, Sheet, StatusBadge, Switch, TextField } from "@dockwell/ui";
import { msg } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { sentence } from "../../lib/errors";
import { useMay } from "../auth/may";
import { useAuthError } from "../auth/messages";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useAllResources } from "../projects/useProjects";
import { RefLink } from "../shell/RefLink";
import { GitLabPushStatus } from "./PushHooks";

function statusBadgeFor(state: GitLabConnectionState) {
  switch (state) {
    case GitLabConnectionState.MISSING_SCOPE:
      return { status: "degraded" as const, label: msg`Missing scope` };
    case GitLabConnectionState.AUTH_FAILED:
      return { status: "down" as const, label: msg`Token refused` };
    case GitLabConnectionState.UNREACHABLE:
      return { status: "down" as const, label: msg`Unreachable` };
    default:
      return { status: "healthy" as const, label: msg`Connected` };
  }
}

/** Card for one saved GitLab connection in Settings -> Integrations -> Git. */
export function GitLabCard({
  connection,
  onManage,
  onChanged,
}: {
  connection: GitLabConnectionInfo;
  onManage: () => void;
  onChanged: () => void;
}) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const explain = useAuthError();
  const may = useMay();
  const mayPlan = may(ChangeService.method.proposeChange, { install: true });
  const mayCheck = may(GitProviderService.method.checkGitLabConnection);
  const [showHooks, setShowHooks] = useState(false);
  const apps = connection.pushHooks.filter((hook) => !hook.removing).length;
  const held = connection.pushHooks.filter((hook) => hook.held).length;
  const attention = connection.pushHooks.filter((hook) => hook.reason && !hook.held).length;
  const [checking, setChecking] = useState(false);
  const [problem, setProblem] = useState<string>();

  const badge = statusBadgeFor(connection.state);
  let note: string | undefined;
  switch (connection.state) {
    case GitLabConnectionState.AUTH_FAILED:
      note = t`GitLab refused this token; check or replace it in Manage.`;
      break;
    case GitLabConnectionState.MISSING_SCOPE:
      note = t`Needs read_repository to build private repositories, or api to also report CI commit statuses.`;
      break;
    case GitLabConnectionState.UNREACHABLE:
      note = t`Could not reach GitLab on the last check.`;
      break;
    default: {
      const caps = connection.capabilities;
      if (caps && !caps.postStatuses) {
        note = caps.listProjects
          ? t`Builds private repositories and lists projects; add api for CI commit statuses.`
          : t`Builds private repositories; add read_api to pick projects or api for CI commit statuses.`;
      } else if (connection.statusScopeMissing) {
        note = t`CI commit statuses need the api scope; private repository builds stay connected.`;
      }
      break;
    }
  }
  const host = connection.url.replace(/^https?:\/\//, "");
  const scopeLabel = connection.everyProject
    ? t`every project`
    : connection.projects.length === 1
      ? t`1 project`
      : t`${connection.projects.length} projects`;

  const check = async () => {
    setChecking(true);
    setProblem(undefined);
    try {
      await createClient(GitProviderService, transport).checkGitLabConnection({
        name: connection.name,
        url: connection.url,
      });
      onChanged();
    } catch (err) {
      setProblem(explain(err) || sentence(err));
    } finally {
      setChecking(false);
    }
  };

  return (
    <article className="dw-panel integrations-card" aria-label={`GitLab ${connection.name}`}>
      <div className="integrations-card-head">
        <BrandMark brand="gitlab" />
        <StatusBadge status={badge.status} label={i18n._(badge.label)} />
      </div>
      <div className="integrations-card-text">
        <h3 className="integrations-name">{connection.name}</h3>
        <p className="integrations-desc">
          <code>{connection.pathPrefix ? `${host}/${connection.pathPrefix}` : host}</code> · {scopeLabel}
          {note ? <span className="integrations-sub github-unreached">{note}</span> : null}
          {problem ? (
            <span className="integrations-error" role="alert">
              {problem}
            </span>
          ) : null}
        </p>
      </div>
      {connection.pushHooks.length > 0 ? (
        <button type="button" className="integrations-push-summary" onClick={() => setShowHooks(true)}>
          <span className="integrations-push-summary-main">
            {apps === 0 ? t`Webhook removals` : apps === 1 ? t`1 app deploys on push` : t`${apps} apps deploy on push`}
          </span>
          {held > 0 ? (
            <>
              <span aria-hidden="true">·</span>
              <span>{t`${held} on hold`}</span>
            </>
          ) : null}
          {attention > 0 ? (
            <>
              <span aria-hidden="true">·</span>
              <span className="integrations-push-attention">
                <Glyph shape="triangle" size={10} />
                <span>{attention === 1 ? t`1 needs attention` : t`${attention} need attention`}</span>
              </span>
            </>
          ) : null}
        </button>
      ) : null}
      {showHooks ? (
        <GitLabHooksSheet
          title={t`Deploy on push`}
          connection={connection.name}
          hooks={connection.pushHooks}
          onClose={() => setShowHooks(false)}
          onChanged={onChanged}
          onManageConnection={() => {
            setShowHooks(false);
            onManage();
          }}
        />
      ) : null}
      <div className="integrations-actions">
        <Button size="sm" variant="secondary" icon="settings" onClick={onManage} {...mayPlan.off}>
          <Trans>Manage</Trans>
        </Button>
        {mayCheck.allowed ? (
          <Button size="sm" variant="ghost" icon="refresh" loading={checking} onClick={() => void check()}>
            <Trans>Check</Trans>
          </Button>
        ) : null}
      </div>
    </article>
  );
}

export function GitLabHooksSheet({
  title,
  connection,
  hooks,
  onClose,
  onChanged,
  onManageConnection,
}: {
  title: string;
  connection?: string;
  hooks: GitLabHookStatus[];
  onClose: () => void;
  onChanged: () => void;
  onManageConnection?: () => void;
}) {
  const { t } = useLingui();
  const may = useMay();
  const canTest = may(ChangeService.method.proposeChange, { install: true }).allowed;
  return (
    <Sheet
      open
      title={title}
      subtitle={connection}
      onClose={onClose}
      footer={<Button variant="secondary" onClick={onClose}>{t`Done`}</Button>}
    >
      <div className="integrations-push-hooks">
        {hooks.map((hook) => (
          <div key={hook.hookId} className="integrations-push-hook">
            {hook.serviceId && !hook.serviceRemoved ? (
              <RefLink kind="app" id={hook.serviceId}>
                {hook.serviceName || hook.projectPath}
              </RefLink>
            ) : (
              <span>
                {hook.serviceName && hook.serviceRemoved
                  ? t`${hook.serviceName}, removed`
                  : hook.serviceName || hook.projectPath}
              </span>
            )}
            <code className="integrations-push-hook-project">{hook.projectPath}</code>
            <GitLabPushStatus
              hook={hook}
              canTest={canTest}
              onTest={onChanged}
              onManageConnection={onManageConnection}
              inIntegrations
            />
          </div>
        ))}
      </div>
    </Sheet>
  );
}

/** Empty-state card inviting an admin to connect GitLab for commit statuses. */
export function GitLabConnectCard({ onConnect }: { onConnect: () => void }) {
  const { t } = useLingui();
  const may = useMay();
  const mayPlan = may(ChangeService.method.proposeChange, { install: true });
  return (
    <article className="dw-panel integrations-card" aria-label="GitLab">
      <div className="integrations-card-head">
        <BrandMark brand="gitlab" />
        <span className="settings-meta">{t`Not connected`}</span>
      </div>
      <div className="integrations-card-text">
        <h3 className="integrations-name">GitLab</h3>
        <p className="integrations-desc">{t`Private repositories and CI commit statuses`}</p>
      </div>
      <div>
        <Button size="sm" icon="plus" onClick={onConnect} {...mayPlan.off}>
          <Trans>Connect</Trans>
        </Button>
      </div>
    </article>
  );
}

/** Connect or manage a GitLab connection as a normal reviewed change. */
export function GitLabSheet({
  editing,
  onClose,
  onChanged,
}: {
  editing?: GitLabConnectionInfo;
  onClose: () => void;
  onChanged: () => void;
}) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const explain = useAuthError();
  const sheet = useChangeSheet();
  const may = useMay();
  const mayPlan = may(ChangeService.method.proposeChange, { install: true });
  const mayCheck = may(GitProviderService.method.checkGitLabConnection);
  const resources = useAllResources();
  const projects = (resources.data ?? [])
    .filter((r) => r.resource?.kind === "project")
    .map((r) => ({ id: r.id, label: r.displayName || r.resource?.name || r.id }));

  const [name, setName] = useState(editing?.name ?? "gitlab");
  const [url, setUrl] = useState(editing?.url ?? "https://gitlab.com");
  const [token, setToken] = useState("");
  const [pathPrefix, setPathPrefix] = useState(editing?.pathPrefix ?? "");
  const [someProjects, setSomeProjects] = useState(editing ? !editing.everyProject : false);
  const [picked, setPicked] = useState<string[]>(editing?.projects ?? []);
  const [checking, setChecking] = useState(false);
  const [checked, setChecked] = useState<CheckGitLabConnectionResponse>();
  const [problem, setProblem] = useState<string>();
  const [removing, setRemoving] = useState(false);

  const trimmedName = name.trim();
  const trimmedURL = url.trim();
  const trimmedToken = token.trim();
  const trimmedPrefix = pathPrefix.trim();
  const urlChanged = editing ? trimmedURL.replace(/\/+$/, "") !== editing.url.replace(/\/+$/, "") : false;
  const needsToken = !editing || urlChanged;
  const ready =
    trimmedName !== "" &&
    trimmedURL !== "" &&
    (!needsToken || trimmedToken !== "") &&
    (!someProjects || picked.length > 0);

  const check = async () => {
    setChecking(true);
    setProblem(undefined);
    setChecked(undefined);
    try {
      const res = await createClient(GitProviderService, transport).checkGitLabConnection({
        name: editing?.name ?? "",
        url: trimmedURL,
        token: trimmedToken,
      });
      setChecked(res);
      if (editing) onChanged();
    } catch (err) {
      setProblem(explain(err) || sentence(err));
    } finally {
      setChecking(false);
    }
  };

  const review = () => {
    sheet.open({
      kind: "propose",
      summary: editing ? t`Update the GitLab connection ${trimmedName}` : t`Connect GitLab ${trimmedName}`,
      edits: [
        {
          resource: { kind: "gitlab.connection", name: trimmedName },
          spec: {
            kind: {
              case: "gitlabConnection",
              value: {
                instanceUrl: trimmedURL,
                token: trimmedToken,
                pathPrefix: trimmedPrefix,
                projects: someProjects ? picked : [],
              },
            },
          },
          ...(editing ? { baseRevision: editing.revision } : {}),
        },
      ],
      onClose: (change) => {
        if (change) {
          if (mayCheck.allowed) {
            void createClient(GitProviderService, transport)
              .checkGitLabConnection({ name: trimmedName, url: trimmedURL })
              .catch(() => {})
              .finally(() => onChanged());
          } else {
            onChanged();
          }
          onClose();
        }
      },
    });
  };

  const remove = () => {
    if (!editing) return;
    sheet.open({
      kind: "propose",
      summary: t`Remove the GitLab connection ${editing.name}`,
      edits: [
        {
          resource: { kind: "gitlab.connection", name: editing.name },
          delete: true,
          baseRevision: editing.revision,
        },
      ],
      onClose: (change) => {
        if (change) {
          onChanged();
          onClose();
        }
      },
    });
  };

  return (
    <Sheet
      open
      onClose={onClose}
      title={editing ? t`GitLab connection ${editing.name}` : t`Connect GitLab`}
      subtitle={t`Build private repositories and report CI commit statuses on gitlab.com or self-managed GitLab`}
      footer={
        removing ? (
          <>
            <Button variant="secondary" onClick={() => setRemoving(false)}>
              <Trans>Keep it</Trans>
            </Button>
            <Button variant="danger" onClick={remove} {...mayPlan.off}>
              <Trans>Review removal</Trans>
            </Button>
          </>
        ) : (
          <>
            {editing ? (
              <Button variant="ghost" className="github-remove" onClick={() => setRemoving(true)} {...mayPlan.off}>
                <Trans>Remove</Trans>
              </Button>
            ) : null}
            <Button variant="secondary" onClick={onClose}>
              <Trans>Cancel</Trans>
            </Button>
            <Button variant="primary" disabled={!ready} onClick={review} {...mayPlan.off}>
              <Trans>Review plan</Trans>
            </Button>
          </>
        )
      }
    >
      <div className="github-manage">
        {removing ? (
          <Callout tone="warning" title={t`Remove this GitLab connection?`}>
            {t`Private repositories won't build or report commit statuses through this connection until another connection covers them.`}
          </Callout>
        ) : null}

        <TextField
          label={t`Name`}
          value={name}
          onChange={(e) => setName(e.target.value)}
          disabled={Boolean(editing)}
          placeholder="gitlab"
          hint={t`Lowercase letters, digits and hyphens, such as gitlab or acme-gitlab.`}
        />

        <TextField
          label={t`GitLab URL`}
          value={url}
          onChange={(e) => setUrl(e.target.value)}
          placeholder="https://gitlab.com"
          hint={t`Use https://gitlab.com or your self-managed instance base URL.`}
        />

        <TextField
          label={t`Access token`}
          type="password"
          value={token}
          onChange={(e) => setToken(e.target.value)}
          placeholder={editing && !urlChanged ? t`Leave blank to keep the saved token` : "glpat-..."}
          hint={
            urlChanged
              ? t`Enter a token for the new GitLab URL. Needs read_repository or api scope.`
              : t`Needs read_repository (plus read_api to pick projects) for builds, or api to also report CI commit statuses.`
          }
        />

        <TextField
          label={t`Path prefix`}
          value={pathPrefix}
          onChange={(e) => setPathPrefix(e.target.value)}
          placeholder={t`Optional, such as acme or acme/platform`}
          hint={t`Leave blank to match every repository on this GitLab host.`}
        />

        <div className="github-manage-part">
          <Switch
            checked={someProjects}
            onChange={setSomeProjects}
            label={t`Only some projects`}
            description={t`Limit which projects can pick repositories, build, and report statuses through this connection.`}
          />
          {someProjects ? (
            <fieldset className="github-project-list">
              <legend className="dw-sr">{t`Projects`}</legend>
              {projects.map((p) => (
                <label key={p.id} className="github-project">
                  <input
                    type="checkbox"
                    checked={picked.includes(p.id)}
                    onChange={(event) =>
                      setPicked((was) => (event.target.checked ? [...was, p.id] : was.filter((x) => x !== p.id)))
                    }
                  />
                  <span>{p.label}</span>
                </label>
              ))}
            </fieldset>
          ) : null}
        </div>

        <div className="integrations-actions">
          <Button
            size="sm"
            variant="secondary"
            icon="refresh"
            loading={checking}
            disabled={!trimmedURL || (needsToken && !trimmedToken)}
            onClick={() => void check()}
            {...mayCheck.off}
          >
            <Trans>Check connection</Trans>
          </Button>
        </div>

        {checked ? (
          checked.state === GitLabConnectionState.CONNECTED ? (
            <Callout tone="healthy" title={t`Connected to GitLab`}>
              {!checked.capabilities || checked.capabilities.postStatuses
                ? checked.tokenName
                  ? t`Token ${checked.tokenName} can build private repositories and report commit statuses on ${checked.url || trimmedURL}.`
                  : t`This token can build private repositories and report commit statuses on ${checked.url || trimmedURL}.`
                : checked.capabilities.listProjects
                  ? t`Builds private repositories and lists projects; add api for CI commit statuses.`
                  : t`Builds private repositories; add read_api to pick projects or api for CI commit statuses.`}
            </Callout>
          ) : (
            <Callout
              tone={checked.state === GitLabConnectionState.MISSING_SCOPE ? "warning" : "critical"}
              title={i18n._(statusBadgeFor(checked.state).label)}
            >
              {checked.state === GitLabConnectionState.MISSING_SCOPE
                ? t`This token needs read_repository to build private repositories, or api to also report CI commit statuses.`
                : checked.state === GitLabConnectionState.AUTH_FAILED
                  ? t`GitLab refused this token; check that it is active with read_repository or api scope.`
                  : t`Could not reach ${checked.url || trimmedURL}; check the URL and network access.`}
            </Callout>
          )
        ) : null}

        {problem ? (
          <Callout tone="critical" title={t`Connection check failed`}>
            {problem}
          </Callout>
        ) : null}
      </div>
    </Sheet>
  );
}
