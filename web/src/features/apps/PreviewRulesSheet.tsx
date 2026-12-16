// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DnsCertificateSchema,
  DomainService,
  GitProviderService,
  type PreviewPolicy,
  PreviewSelection,
  PreviewService,
  Role,
} from "@dockwell/api";
import { BrandMark, Button, Callout, SegmentedControl, SelectField, Sheet, Switch, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useMemo, useState } from "react";

import { sentence } from "../../lib/errors";
import { RouterButtonLink } from "../../lib/links";
import { useHolding, useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { providerDisplayName } from "../dns/dns";
import { useFleetView } from "../servers/useFleet";

const MAX_PREVIEW_CHOICES = [1, 3, 5, 10, 20] as const;
const TTL_DAY_CHOICES = [1, 3, 7, 14, 30] as const;

// The API also accepts compound Go durations. Preserve each component
// when a policy entered from the CLI isn't one of the picker presets.
export function useSleepAfterLabel() {
  const { t } = useLingui();
  return (value: string) => {
    if (value === "off") return t`Off`;
    return (value || "30m")
      .replace(/(\d)h(?=\d)/g, "$1h ")
      .replace(/([\d.]+)h/g, (_, hours) => t`${hours} h`)
      .replace(/([\d.]+)m(?!s)/g, (_, minutes) => t`${minutes} min`);
  };
}

function certCoversZone(domains: readonly string[], zone: string): boolean {
  const z = zone.trim().toLowerCase().replace(/\.$/, "");
  if (!z) return false;
  const wildcard = `*.${z}`;
  return domains.some((d) => d.trim().toLowerCase().replace(/\.$/, "") === wildcard);
}

function certSlugForZone(zone: string): string {
  const base = zone
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
  return `wildcard-${base || "previews"}`.slice(0, 60);
}

/**
 * Preview rules editor sheet (ADR 0139). Configures or disables preview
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
  const sleepLabel = useSleepAfterLabel();
  const transport = useTransport();
  const changeSheet = useChangeSheet();
  const may = useMay();
  const maySetSeedLimit = useHolding().grants.some(
    (g) => (g.projectId === "" || g.projectId === projectId) && (g.role === Role.ADMIN || g.role === Role.OWNER),
  );
  const mayPlanCert = may(ChangeService.method.proposeChange, { install: true }).allowed;
  const fleet = useFleetView();
  const servers = fleet.servers ?? [];
  const dnsQuery = useQuery(DomainService.method.listDnsProviders, { projectId }, { enabled: projectId !== "" });
  const certsQuery = useQuery(DomainService.method.listCertificates, {}, { enabled: projectId !== "" });
  const reposQuery = useQuery(
    GitProviderService.method.listGitRepositories,
    { project: projectId },
    { enabled: projectId !== "" },
  );

  const dnsProviders = dnsQuery.data?.providers ?? [];
  const repos = reposQuery.data?.repositories ?? [];
  const certs = certsQuery.data?.certificates ?? [];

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
  const [seed, setSeed] = useState(policy?.seed ?? false);
  const [seedLimit, setSeedLimit] = useState(String(policy?.seedLimitGib || 2));
  const [maxPreviews, setMaxPreviews] = useState(String(policy?.maxPreviews || 5));
  const [sleepAfter, setSleepAfter] = useState(policy?.sleepAfter || "30m");
  const [memoryGib, setMemoryGib] = useState(String(policy?.memoryGib || 4));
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

  const dnsKindCounts = useMemo(() => {
    const counts = new Map<string, number>();
    for (const p of dnsProviders) {
      const k = p.provider || "cloudflare";
      counts.set(k, (counts.get(k) ?? 0) + 1);
    }
    return counts;
  }, [dnsProviders]);

  const selectedDns = dnsProviders.find((p) => p.name === dnsProvider);
  const trimmedZone = zone.trim().replace(/\.$/, "");
  const hasWildcardCert = useMemo(() => {
    if (!trimmedZone) return true;
    return certs.some((c) => certCoversZone(c.domains, trimmedZone));
  }, [certs, trimmedZone]);

  const maxOptions = useMemo(() => {
    const cur = Number.parseInt(maxPreviews, 10);
    const nums: number[] = [...MAX_PREVIEW_CHOICES];
    if (cur > 0 && !nums.includes(cur)) {
      nums.push(cur);
      nums.sort((a, b) => a - b);
    }
    return nums.map((n) => ({ value: String(n), label: n === 1 ? t`1 preview` : t`${n} previews` }));
  }, [maxPreviews, t]);

  const ttlOptions = useMemo(() => {
    const cur = Number.parseInt(ttlDays, 10);
    const nums: number[] = [...TTL_DAY_CHOICES];
    if (cur > 0 && !nums.includes(cur)) {
      nums.push(cur);
      nums.sort((a, b) => a - b);
    }
    return nums.map((n) => ({ value: String(n), label: n === 1 ? t`1 day` : t`${n} days` }));
  }, [ttlDays, t]);

  const addWildcardCert = () => {
    if (!trimmedZone || !dnsProvider) return;
    changeSheet.open({
      kind: "propose",
      summary: `Add wildcard certificate for *.${trimmedZone}`,
      edits: [
        {
          resource: { kind: "certificate", name: certSlugForZone(trimmedZone) },
          spec: {
            kind: {
              case: "certificate",
              value: create(DnsCertificateSchema, {
                domains: [`*.${trimmedZone}`],
                dnsProvider,
                projects: [projectId],
              }),
            },
          },
        },
      ],
      onClose: () => {
        void certsQuery.refetch();
      },
    });
  };

  const submit = async () => {
    setError(null);
    if (enabled) {
      if (!server) {
        setError(t`Choose which server runs previews.`);
        return;
      }
      if (!trimmedZone) {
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
        zone: enabled ? trimmedZone : "",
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
        seed,
        seedLimitGib: Number(seedLimit),
        maxPreviews: maxNum,
        ttlDays: ttlNum,
        sleepAfter,
        memoryGib: Number(memoryGib),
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
      subtitle={environmentName ? t`From ${environmentName}` : undefined}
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

            <div className="preview-rules-field">
              <TextField
                label={t`Preview domain`}
                placeholder="preview.example.com"
                value={zone}
                onChange={(e) => setZone(e.target.value)}
                hint={
                  trimmedZone
                    ? t`Previews serve under *.${trimmedZone}.`
                    : t`Previews serve under a wildcard subdomain using a shared certificate.`
                }
              />
              {trimmedZone && certsQuery.isSuccess && !hasWildcardCert ? (
                <div className="preview-rules-cert-hint">
                  <span className="preview-card-meta">
                    <Trans>No wildcard certificate covers *.{trimmedZone} yet.</Trans>
                  </span>
                  {mayPlanCert && dnsProvider ? (
                    <Button size="sm" variant="ghost" onClick={addWildcardCert}>
                      <Trans>Add wildcard certificate</Trans>
                    </Button>
                  ) : (
                    <RouterButtonLink to="/domains" size="sm" variant="ghost">
                      <Trans>Manage certificates</Trans>
                    </RouterButtonLink>
                  )}
                </div>
              ) : null}
            </div>

            <div className="preview-rules-provider-wrap">
              <SelectField
                label={t`DNS provider`}
                value={dnsProvider}
                options={[
                  {
                    value: "",
                    label: dnsProviders.length === 0 ? t`No DNS provider connected` : t`Choose a DNS provider`,
                  },
                  ...dnsProviders.map((p) => {
                    const kind = p.provider || "cloudflare";
                    const base = providerDisplayName(kind);
                    const multi = (dnsKindCounts.get(kind) ?? 0) > 1;
                    return { value: p.name, label: multi ? `${base} (${p.name})` : base };
                  }),
                ]}
                onChange={(e) => setDnsProvider(e.target.value)}
              />
              {selectedDns ? (
                <BrandMark
                  brand={(selectedDns.provider || "cloudflare") === "cloudflare" ? "cloudflare" : undefined}
                  icon="globe"
                  size={36}
                />
              ) : null}
            </div>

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
                      { value: "all", label: t`Every open pull request` },
                      { value: "label", label: t`Labeled` },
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
              <SelectField
                label={t`Database seed`}
                value={seed ? "latest" : "none"}
                options={[
                  { value: "none", label: t`None` },
                  { value: "latest", label: t`Newest eligible backup` },
                ]}
                onChange={(e) => setSeed(e.target.value === "latest")}
              />
              {seed ? (
                <SelectField
                  label={t`Backup size limit`}
                  value={seedLimit}
                  disabled={!maySetSeedLimit}
                  options={Array.from({ length: 20 }, (_, i) => ({ value: String(i + 1), label: t`${i + 1} GiB` }))}
                  onChange={(e) => setSeedLimit(e.target.value)}
                />
              ) : null}
              <SelectField
                label={t`Sleep after`}
                value={sleepAfter}
                options={Array.from(new Set(["off", "10m", "30m", "1h", "4h", "24h", sleepAfter])).map((value) => ({
                  value,
                  label: sleepLabel(value),
                }))}
                onChange={(e) => setSleepAfter(e.target.value)}
              />
              <SelectField
                label={t`Memory per server`}
                value={memoryGib}
                options={Array.from(new Set([1, 2, 4, 8, 16, 32, Number(memoryGib)]))
                  .sort((a, b) => a - b)
                  .map((n) => ({ value: String(n), label: `${n} GiB` }))}
                onChange={(e) => setMemoryGib(e.target.value)}
              />
            </div>
            <div className="preview-rules-numbers">
              <SelectField
                label={t`Maximum open previews`}
                value={maxPreviews}
                options={maxOptions}
                onChange={(e) => setMaxPreviews(e.target.value)}
              />
              <SelectField
                label={t`Close after`}
                value={ttlDays}
                options={ttlOptions}
                onChange={(e) => setTtlDays(e.target.value)}
              />
            </div>
          </>
        ) : null}
      </div>
    </Sheet>
  );
}
