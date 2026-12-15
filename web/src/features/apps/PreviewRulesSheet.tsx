// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { DomainService, GitProviderService, type PreviewPolicy, PreviewSelection, PreviewService } from "@dockwell/api";
import { Button, Callout, SegmentedControl, SelectField, Sheet, Switch, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useState } from "react";

import { sentence } from "../../lib/errors";
import { useFleetView } from "../servers/useFleet";

/**
 * Preview rules editor sheet (ADR 0139, slice 3). Configures or disables preview
 * rules on a source environment and opens the resulting plan in ChangeSheet.
 */
export function PreviewRulesSheet({
  projectId,
  environmentId,
  environmentName,
  policy,
  onPlanned,
  onClose,
}: {
  projectId: string;
  environmentId: string;
  environmentName: string;
  policy?: PreviewPolicy | undefined;
  onPlanned: (changeId: string) => void;
  onClose: () => void;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const fleet = useFleetView();
  const servers = fleet.servers ?? [];
  const dnsQuery = useQuery(DomainService.method.listDnsProviders, { projectId }, { enabled: projectId !== "" });
  const reposQuery = useQuery(
    GitProviderService.method.listGitRepositories,
    { project: projectId },
    { enabled: projectId !== "" },
  );

  const dnsProviders = dnsQuery.data?.providers ?? [];
  const repos = reposQuery.data?.repositories ?? [];

  const [enabled, setEnabled] = useState(policy ? policy.enabled : true);
  const [server, setServer] = useState(policy?.server ?? "");
  const [zone, setZone] = useState(policy?.zone ?? "");
  const [dnsProvider, setDnsProvider] = useState(policy?.dnsProvider ?? "");
  const [repository, setRepository] = useState(policy?.repositoryName ?? "");
  const [selection, setSelection] = useState<"all" | "label">(
    policy?.selection === PreviewSelection.LABEL ? "label" : "all",
  );
  const [label, setLabel] = useState(policy?.label ?? "");
  const [includeDrafts, setIncludeDrafts] = useState(policy?.includeDrafts ?? false);
  const [maxPreviews, setMaxPreviews] = useState(String(policy?.maxPreviews || 5));
  const [ttlDays, setTtlDays] = useState(String(policy?.ttlDays || 7));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Pick sensible defaults when only one server or DNS provider exists.
  useEffect(() => {
    if (!server && servers.length === 1 && servers[0]?.id) {
      setServer(servers[0].id);
    }
  }, [server, servers]);

  useEffect(() => {
    if (!dnsProvider && dnsProviders.length === 1 && dnsProviders[0]?.name) {
      setDnsProvider(dnsProviders[0].name);
    }
  }, [dnsProvider, dnsProviders]);

  const submit = async () => {
    setError(null);
    if (enabled) {
      if (!server) {
        setError(t`Choose which server runs previews.`);
        return;
      }
      if (!zone.trim()) {
        setError(t`Enter a preview domain, such as preview.example.com.`);
        return;
      }
      if (selection === "label" && repository && !label.trim()) {
        setError(t`Enter the pull request label that opens previews.`);
        return;
      }
    }
    const maxNum = Math.max(1, Number.parseInt(maxPreviews, 10) || 5);
    const ttlNum = Math.max(1, Number.parseInt(ttlDays, 10) || 7);

    setBusy(true);
    try {
      const client = createClient(PreviewService, transport);
      const res = await client.planPreviewPolicy({
        id: environmentId,
        project: projectId,
        enabled,
        server: enabled ? server : "",
        zone: enabled ? zone.trim() : "",
        dnsProvider: enabled ? dnsProvider : "",
        repository: enabled ? repository : "",
        selection:
          enabled && repository
            ? selection === "label"
              ? PreviewSelection.LABEL
              : PreviewSelection.ALL
            : PreviewSelection.UNSPECIFIED,
        label: enabled && repository && selection === "label" ? label.trim() : "",
        includeDrafts: enabled && repository ? includeDrafts : false,
        maxPreviews: maxNum,
        ttlDays: ttlNum,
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
      title={t`Preview rules`}
      subtitle={environmentName ? t`Source environment ${environmentName}` : undefined}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" icon="check" loading={busy} onClick={() => void submit()}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <div className="preview-approve-body">
        {error ? (
          <Callout tone="critical" title={t`Can't plan preview rules`}>
            {error}
          </Callout>
        ) : null}

        <div className="preview-cap-row">
          <div className="preview-cap-text">
            <span className="preview-cap-name">
              <Trans>Enable previews</Trans>
            </span>
            <span className="preview-cap-desc">
              <Trans>Allow pull request and branch previews cloned from this environment.</Trans>
            </span>
          </div>
          <Switch checked={enabled} onChange={setEnabled} disabled={busy} aria-label={t`Enable previews`} />
        </div>

        {enabled ? (
          <>
            <SelectField
              label={t`Preview server`}
              value={server}
              options={[
                { value: "", label: t`Choose a server` },
                ...servers.map((s) => ({ value: s.id, label: s.name || s.id })),
              ]}
              onChange={(e) => setServer(e.target.value)}
            />

            <TextField
              label={t`Preview domain`}
              placeholder="preview.example.com"
              value={zone}
              onChange={(e) => setZone(e.target.value)}
              hint={t`Previews serve under *.your-domain using a shared wildcard certificate.`}
            />

            <SelectField
              label={t`DNS provider`}
              value={dnsProvider}
              options={[
                {
                  value: "",
                  label: dnsProviders.length === 0 ? t`No DNS provider connected` : t`Choose a DNS provider`,
                },
                ...dnsProviders.map((p) => ({ value: p.name, label: p.name })),
              ]}
              onChange={(e) => setDnsProvider(e.target.value)}
            />

            <SelectField
              label={t`GitHub repository`}
              value={repository}
              options={[
                { value: "", label: t`Manual branch previews only` },
                ...repos.map((r) => ({ value: r.fullName, label: r.fullName })),
              ]}
              onChange={(e) => setRepository(e.target.value)}
            />

            {repository ? (
              <>
                <div className="preview-rules-field">
                  <span className="dw-text-label">
                    <Trans>Create previews for</Trans>
                  </span>
                  <SegmentedControl
                    value={selection}
                    onChange={(v) => setSelection(v as "all" | "label")}
                    options={[
                      { value: "all", label: t`Every open PR` },
                      { value: "label", label: t`Labelled PRs` },
                    ]}
                    aria-label={t`Create previews for`}
                  />
                </div>

                {selection === "label" ? (
                  <TextField
                    label={t`Pull request label`}
                    placeholder="preview"
                    value={label}
                    onChange={(e) => setLabel(e.target.value)}
                  />
                ) : null}

                <div className="preview-cap-row">
                  <div className="preview-cap-text">
                    <span className="preview-cap-name">
                      <Trans>Include draft pull requests</Trans>
                    </span>
                  </div>
                  <Switch
                    checked={includeDrafts}
                    onChange={setIncludeDrafts}
                    disabled={busy}
                    aria-label={t`Include draft pull requests`}
                  />
                </div>
              </>
            ) : null}

            <div className="preview-rules-numbers">
              <TextField
                label={t`Maximum open previews`}
                type="number"
                min={1}
                max={20}
                value={maxPreviews}
                onChange={(e) => setMaxPreviews(e.target.value)}
              />
              <TextField
                label={t`Close after (days)`}
                type="number"
                min={1}
                max={90}
                value={ttlDays}
                onChange={(e) => setTtlDays(e.target.value)}
              />
            </div>
          </>
        ) : null}
      </div>
    </Sheet>
  );
}
