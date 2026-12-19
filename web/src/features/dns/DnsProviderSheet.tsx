// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  Capability,
  CapabilityState,
  ChangeService,
  type CheckDnsProviderResponse,
  type DnsProviderInfo,
  DnsProviderState,
  DnsScopeCheck_State,
  DomainService,
} from "@dockwell/api";
import { Advanced, Button, Callout, SelectField, Sheet, StatusBadge, Switch, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useId, useMemo, useRef, useState } from "react";

import { sentence } from "../../lib/errors";
import { StateLine } from "../apps/DomainStep";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useAllResources } from "../projects/useProjects";
import {
  CLOUDFLARE_TOKENS,
  DESEC_TOKENS,
  DIGITALOCEAN_TOKENS,
  type DnsProviderKind,
  freeProviderName,
  HETZNER_TOKENS,
  providerDisplayName,
} from "./dns";
import { Policies, Route53Policy } from "./GuardedDns";
import "./Dns.css";

/** How long typing pauses before a token is checked. */
const CHECK_AFTER_MS = 600;

/**
 * Connects Cloudflare's DNS, or changes a connection, as a plan (ADR 0088). A person
 * pastes an API token; the control plane checks it as they type and lists the zones
 * it reaches, the only one picked, and others for them to pick, as each picked is
 * written in; it writes and deletes a TXT record in each, saying Can write DNS before
 * anything is planned. A token that reaches more than is picked says so, with where to
 * scope it. The plan saves the token, sealed, and it
 * never comes back. Changing one asks for no token again.
 */
export function DnsProviderSheet({
  existing,
  editing,
  initialProvider,
  initialUseCloudProject,
  hetznerCloudConnected = false,
  onClose,
}: {
  existing: readonly DnsProviderInfo[];
  editing?: DnsProviderInfo;
  initialProvider?: DnsProviderKind;
  initialUseCloudProject?: boolean;
  hetznerCloudConnected?: boolean;
  onClose: () => void;
}) {
  const { t } = useLingui();
  const may = useMay();
  const mayPlan = may(ChangeService.method.proposeChange, { install: true });
  // Checking writes in the zones, so it's an admin's too, signed in.
  const mayCheck = may(DomainService.method.checkDnsProvider);
  const transport = useTransport();
  const client = useMemo(() => createClient(DomainService, transport), [transport]);
  const sheet = useChangeSheet();

  const providerKind: DnsProviderKind = (editing?.provider || initialProvider || "cloudflare") as DnsProviderKind;
  const rfc = providerKind === "rfc2136";
  const aws = providerKind === "route53";
  const [accessKeyId, setAccessKeyId] = useState("");
  const [hosted, setHosted] = useState<{ zone: string; detail: string }[]>([]);
  const rest = aws || providerKind === "desec" || providerKind === "digitalocean";
  const isDesec = providerKind === "desec";
  const [server, setServer] = useState(editing?.rfc2136Server ?? "");
  const [keyName, setKeyName] = useState(editing?.rfc2136KeyName ?? "dockwell");
  const [allowPrivate, setAllowPrivate] = useState(editing?.allowPrivate ?? false);
  const [algorithm, setAlgorithm] = useState(editing?.rfc2136Algorithm || "hmac-sha256");
  const [zoneText, setZoneText] = useState(aws ? "" : (editing?.zones.join(", ") ?? ""));
  const isHetzner = providerKind === "hetzner";
  const displayName = providerDisplayName(providerKind);
  const tokenUrl = isHetzner
    ? HETZNER_TOKENS
    : isDesec
      ? DESEC_TOKENS
      : providerKind === "digitalocean"
        ? DIGITALOCEAN_TOKENS
        : CLOUDFLARE_TOKENS;

  const resources = useAllResources();
  const projects = (resources.data ?? [])
    .filter((r) => r.resource?.kind === "project")
    .map((r) => ({ id: r.id, label: r.displayName || r.resource?.name || r.id }));
  const [everyProject, setEveryProject] = useState(editing?.everyProject ?? true);
  const [selected, setSelected] = useState(editing?.projects ?? []);
  const [useCloudProject, setUseCloudProject] = useState(
    isHetzner ? (editing?.useCloudProject ?? initialUseCloudProject ?? false) : false,
  );
  const [token, setToken] = useState("");
  const [tunnelToken, setTunnelToken] = useState("");
  const [clearTunnelToken, setClearTunnelToken] = useState(false);
  const [recheck, setRecheck] = useState(0);
  const immediateCheck = useRef(false);
  // The zones picked, once the check has said which the token reaches: the only one
  // it reaches, or none of several, as a check writes in each one picked; until
  // then, the saved ones.
  const [picked, setPicked] = useState<string[] | undefined>(editing && !aws ? [...editing.zones] : undefined);
  const [typedName, setTypedName] = useState<string>();
  const [answer, setAnswer] = useState<CheckDnsProviderResponse>();
  const [checking, setChecking] = useState(false);
  const [failure, setFailure] = useState<string>();
  // deSEC may refuse to list a restricted token's domains: then they're typed, as RFC 2136's are.
  const [unlisted, setUnlisted] = useState(false);
  // The zones the token reached when none was picked yet, kept apart from a
  // later check of the picked ones, which names only those.
  const [discovered, setDiscovered] = useState<string[]>([]);
  const asked = useRef(0);

  const name = editing?.name ?? typedName ?? freeProviderName(providerKind, existing);
  const canReuseCloudToken =
    isHetzner && (hetznerCloudConnected || Boolean(editing?.useCloudProject) || Boolean(initialUseCloudProject));
  const effectiveUseCloudProject = isHetzner && useCloudProject;
  // M3: Switching off Cloud token reuse requires a newly checked standalone token.
  const turningOffCloudReuse = Boolean(editing?.useCloudProject) && !effectiveUseCloudProject;
  const keepAWS = aws && editing && !accessKeyId && !token;
  const route53 = aws && !keepAWS ? { accessKeyId, secretAccessKey: token, hostedZoneIds: picked ?? [] } : undefined;
  const resetAWS = () => {
    setPicked(undefined);
    setHosted([]);
    setUnlisted(false);
    setZoneText("");
    setAnswer(undefined);
  };
  const tsig = { server, keyName, algorithm, allowPrivate, secret: token };
  // A saved secret is reused only for the same key, server and zones; a saved
  // token only for the same zones.
  const keyChanged =
    editing &&
    ((!aws && picked?.join() !== editing.zones.join()) ||
      (aws && !keepAWS) ||
      (rfc &&
        (server !== editing.rfc2136Server ||
          keyName !== editing.rfc2136KeyName ||
          algorithm !== editing.rfc2136Algorithm ||
          allowPrivate !== editing.allowPrivate)));
  const checkable =
    (!aws || Boolean(keepAWS || (accessKeyId && token))) &&
    (!rfc || (server !== "" && keyName !== "" && Boolean(picked?.length) && (!keyChanged || token !== ""))) &&
    (!rest || !keyChanged || token !== "") &&
    mayCheck.allowed &&
    (effectiveUseCloudProject || token !== "" || (editing !== undefined && !turningOffCloudReuse));
  // No zone picked yet and none of several picked ask the same, so neither asks again.
  const what = JSON.stringify([
    providerKind,
    rfc ? tsig : null,
    route53,
    effectiveUseCloudProject,
    effectiveUseCloudProject ? "" : token,
    isHetzner ? "" : tunnelToken,
    isHetzner ? false : clearTunnelToken,
    picked ?? [],
    recheck,
  ]);
  // biome-ignore lint/correctness/useExhaustiveDependencies: it checks again whenever the token or the zones change, which `what` holds
  useEffect(() => {
    const mine = ++asked.current;
    setFailure(undefined);
    if (!checkable) {
      setAnswer(undefined);
      setChecking(false);
      return;
    }
    setChecking(true);
    const delay = immediateCheck.current ? 0 : CHECK_AFTER_MS;
    immediateCheck.current = false;
    const timer = setTimeout(async () => {
      try {
        const sendingNewToken = !effectiveUseCloudProject && token !== "";
        const keepSavedTunnel =
          !isHetzner && Boolean(editing?.tunnelApiTokenSet) && !clearTunnelToken && tunnelToken === "";
        const sendName =
          turningOffCloudReuse ||
          (effectiveUseCloudProject && !editing?.useCloudProject) ||
          (sendingNewToken && !keepSavedTunnel)
            ? ""
            : (editing?.name ?? "");
        const said = await client.checkDnsProvider({
          name: rfc ? (editing?.name ?? "") : sendName,
          ...(rfc ? { rfc2136: tsig } : {}),
          ...(route53 ? { route53 } : {}),
          provider: providerKind,
          apiToken: rfc || aws || effectiveUseCloudProject ? "" : token,
          useCloudProject: effectiveUseCloudProject,
          zones: aws ? [] : (picked ?? []),
          ...(!isHetzner && tunnelToken !== "" ? { tunnelApiToken: tunnelToken } : {}),
          ...(!isHetzner && clearTunnelToken ? { clearTunnelApiToken: true } : {}),
        });
        if (mine !== asked.current) return;
        setAnswer(said);
        if (aws) {
          if (!picked?.length && said.state === DnsProviderState.REACHES) {
            setHosted(said.zones);
            setUnlisted(!said.zones.length && Boolean(said.detail));
            if (!keepAWS && picked === undefined && said.zones.length === 1) setPicked(said.zones.map((z) => z.detail));
          }
          return;
        }
        if (
          (picked ?? []).length === 0 &&
          (said.state === DnsProviderState.REACHES || said.state === DnsProviderState.WRITES)
        ) {
          setDiscovered([...said.reaches]);
        }
        if (rest && (picked ?? []).length === 0 && said.state === DnsProviderState.REACHES) {
          setUnlisted(said.reaches.length === 0 && said.detail !== "");
        }
        // The only zone the token reaches, picked; of several, none until a person picks.
        if (picked === undefined && said.state === DnsProviderState.REACHES && !(rest && said.reaches.length === 0)) {
          setPicked(said.reaches.length === 1 ? [...said.reaches] : []);
        }
      } catch (err) {
        if (mine === asked.current) setFailure(sentence(err));
      } finally {
        if (mine === asked.current) setChecking(false);
      }
    }, delay);
    return () => clearTimeout(timer);
  }, [what, checkable]);

  const checkAgain = () => {
    if (!checkable || checking) return;
    immediateCheck.current = true;
    setRecheck((n) => n + 1);
  };

  const zones = aws ? (keepAWS ? editing.zones : picked?.length ? (answer?.reaches ?? []) : []) : (picked ?? []);
  const writes =
    (rfc
      ? answer?.state === DnsProviderState.REACHES
      : rest
        ? answer?.state === DnsProviderState.REACHES &&
          (answer?.scope.length ?? 0) > 0 &&
          // A token that can't add or delete records can't keep them.
          !answer.scope.some(
            (c) => (c.operation === "add" || c.operation === "delete") && c.state === DnsScopeCheck_State.LACKS,
          )
        : answer?.state === DnsProviderState.WRITES) &&
    !checking &&
    !failure &&
    checkable;
  // Widening keeps the projects it named: they may still prove any name in its zones
  // by DNS, which every project alone allows only for names their routes publish.
  const namedProjects = everyProject ? [...new Set(editing?.projects ?? [])].sort() : [...new Set(selected)].sort();
  const reachChanged =
    editing !== undefined &&
    (everyProject !== editing.everyProject || namedProjects.join() !== [...new Set(editing.projects)].sort().join());
  const cloudLinkChanged = editing !== undefined && effectiveUseCloudProject !== editing.useCloudProject;
  const tunnelChanged = !isHetzner && (tunnelToken !== "" || clearTunnelToken);
  const hasSecondTunnel =
    !isHetzner && (tunnelToken !== "" || (Boolean(editing?.tunnelApiTokenSet) && !clearTunnelToken));
  const tunnelCap = answer?.capabilities.find((c) => c.capability === Capability.TUNNELS);
  // D1: While a typed second tunnel token doesn't pass verification/Tunnel edit,
  // keep Review plan disabled so a broken token can't be saved. Allow UNKNOWN
  // only when the token verified and only its own rights record is unreadable.
  const tunnelTokenOk =
    isHetzner ||
    tunnelToken === "" ||
    (!checking &&
      (tunnelCap?.state === CapabilityState.HAS ||
        (tunnelCap?.state === CapabilityState.UNKNOWN && Boolean(answer?.tunnelTokenVerified))));
  const providerChanged =
    !editing ||
    ((rfc || rest) && keyChanged) ||
    token !== "" ||
    tunnelChanged ||
    cloudLinkChanged ||
    zones.join() !== editing.zones.join();
  const reachReady = everyProject || namedProjects.length > 0;
  const hasCredential = effectiveUseCloudProject || token !== "" || (editing !== undefined && !turningOffCloudReuse);
  const ready =
    hasCredential && zones.length > 0 && reachReady && tunnelTokenOk && (providerChanged ? writes : reachChanged);
  const offered = [...new Set([...discovered, ...(answer?.reaches ?? []), ...(editing?.zones ?? [])])].sort();
  // The token reaches more than it's used for, whether or not it has written yet.
  const good = answer?.state === DnsProviderState.WRITES || answer?.state === DnsProviderState.REACHES;
  const wider = !aws && good && !checking && (answer?.reaches.length ?? 0) > zones.length;
  const dnsLacks = answer?.capabilities.find(
    (c) => c.capability === Capability.DNS && c.state === CapabilityState.LACKS,
  );
  const showCloudflareCaps =
    !isHetzner &&
    !checking &&
    answer !== undefined &&
    answer.capabilities.length > 0 &&
    (answer.state === DnsProviderState.WRITES ||
      answer.state === DnsProviderState.REACHES ||
      answer.state === DnsProviderState.CANT_WRITE);
  const hasMissingCapability =
    answer?.capabilities.some((c) => c.state === CapabilityState.LACKS || c.state === CapabilityState.UNKNOWN) ?? false;
  const canCheckAgain =
    checkable &&
    !checking &&
    answer !== undefined &&
    (rfc ||
      rest ||
      hasMissingCapability ||
      answer.state === DnsProviderState.CANT_WRITE ||
      answer.state === DnsProviderState.REFUSED ||
      answer.state === DnsProviderState.UNREACHABLE);

  const review = () =>
    sheet.open({
      kind: "propose",
      summary: editing
        ? t`Change the DNS provider ${name}`
        : rfc
          ? t`Prove names by DNS through RFC 2136`
          : rest
            ? t`Prove names by DNS through ${displayName}`
            : isHetzner
              ? t`Prove names by DNS through Hetzner`
              : t`Prove names by DNS through Cloudflare`,
      edits: [
        {
          resource: { kind: "dns.provider", name },
          baseRevision: editing?.revision,
          // An edit is the whole spec, including each zone still set to Full (strict).
          spec: {
            kind: {
              case: "dnsProvider",
              value: {
                provider: providerKind,
                ...(rfc ? { rfc2136: tsig } : {}),
                ...(route53 ? { route53: { ...route53, hostedZoneIds: answer?.zones.map((z) => z.detail) } } : {}),
                zones,
                apiToken: rfc || aws || effectiveUseCloudProject ? "" : token,
                useCloudProject: effectiveUseCloudProject,
                projects: namedProjects,
                everyProject,
                strictZones: isHetzner || rest ? [] : (editing?.strictZones ?? []).filter((z) => zones.includes(z)),
                ...(!isHetzner && tunnelToken !== "" ? { tunnelApiToken: tunnelToken } : {}),
                ...(!isHetzner && clearTunnelToken ? { clearTunnelApiToken: true } : {}),
              },
            },
          },
        },
      ],
      onClose: (change) => {
        if (change) onClose();
      },
    });
  const remove = () =>
    sheet.open({
      kind: "propose",
      summary: t`Remove the DNS provider ${name}`,
      edits: [{ resource: { kind: "dns.provider", name }, baseRevision: editing?.revision, delete: true }],
      onClose: (change) => {
        if (change) onClose();
      },
    });

  const stateLabel = (a: CheckDnsProviderResponse) => {
    switch (a.state) {
      case DnsProviderState.WRITES:
        return zones.length === 1 ? t`Can write DNS for ${zones[0]}` : t`Can write DNS for ${zones.length} zones`;
      case DnsProviderState.REFUSED:
        return aws ? t`Access key refused` : t`Wrong token`;
      case DnsProviderState.CANT_WRITE:
        return t`Can't write DNS`;
      case DnsProviderState.REACHES:
        if (aws) {
          if (a.scope.length) return t`Access key verified`;
          if (unlisted) return t`Enter hosted zone IDs`;
          return a.reaches.length ? t`Pick hosted zones` : t`No public hosted zones`;
        }
        if (rest) {
          if (zones.length > 0) return a.scope.length > 0 ? t`Token verified` : t`Checking`;
          return unlisted ? t`Token works · enter its domains` : t`Token works · pick its zones`;
        }
        return rfc ? t`Signed queries verified` : zones.length === 0 ? t`Token works · pick its zones` : t`Checking`;
    }
    if (rest && /too many requests|request budget/.test(a.detail)) return t`Out of requests at ${displayName}`;
    return t`Can't reach ${displayName}`;
  };
  const stateStatus = (a: CheckDnsProviderResponse) =>
    a.state === DnsProviderState.WRITES
      ? "healthy"
      : a.state === DnsProviderState.REACHES
        ? rfc || rest || zones.length === 0
          ? "healthy"
          : "deploying"
        : a.state === DnsProviderState.UNREACHABLE
          ? "unknown"
          : "down";
  const zoneIdPrefix = useId();
  const translateDetail = (raw: string): string => {
    if (!raw) return "";
    // deSEC's and DigitalOcean's answers already say what to do, and when.
    if (rest) return raw;
    const low = raw.toLowerCase();
    if (dnsLacks) {
      return isHetzner
        ? t`This Hetzner token lacks write access for DNS. Create a Read & Write API token in Hetzner Console, then paste it here.`
        : t`This Cloudflare token lacks DNS:Edit permission for this zone.`;
    }
    if (low.includes("secondary zone")) {
      return t`This is a secondary zone, so Dockwell can't edit its records here. Switch it to a primary zone at ${displayName} or connect its primary DNS provider.`;
    }
    if (low.includes("maintenance")) {
      return t`${displayName} DNS is under maintenance. Wait a few minutes and try again.`;
    }
    if (low.includes("record limit") || low.includes("resource_limit_exceeded")) {
      return t`This ${displayName} zone or project reached its DNS record limit. Remove unused records or raise the limit in ${displayName} Console.`;
    }
    if (low.includes("change protection") || low.includes("(protected)")) {
      return t`Change protection is enabled on this RRSet at ${displayName}. Remove change protection and try again.`;
    }
    if (low.includes("locked by another") || low.includes("(locked)")) {
      return t`Another operation is locking this resource at ${displayName}. Wait a moment and try again.`;
    }
    if (low.includes("updated this hetzner rrset at the same time") || low.includes("(conflict)")) {
      return t`Another change updated this RRSet at the same time. Try again.`;
    }
    if (low.includes("temporary check record")) {
      return t`Dockwell wrote a temporary check record and couldn't remove it yet. Dockwell will retry removing it automatically; check again shortly.`;
    }
    if (low.includes("too many requests") || low.includes("rate limit") || low.includes("api limit")) {
      return t`Too many requests at ${displayName}. Wait a minute and try again.`;
    }
    return raw;
  };
  const topDetail =
    answer &&
    !checking &&
    answer.state !== DnsProviderState.WRITES &&
    answer.detail &&
    !(showCloudflareCaps && dnsLacks)
      ? translateDetail(answer.detail)
      : "";
  const mainTokenUrl =
    answer?.tokenUrl ||
    answer?.capabilities.find((c) => c.capability !== Capability.TUNNELS && c.fixUrl)?.fixUrl ||
    tokenUrl;
  const secondTokenUrl = answer?.tunnelTokenUrl || tunnelCap?.fixUrl || mainTokenUrl;
  const mainMakes = Boolean(answer?.mainTokenMakesTokens || (answer?.makesTokens && !answer?.tunnelTokenMakesTokens));
  const tunnelMakes = Boolean(answer?.tunnelTokenMakesTokens);
  const narrowTokenUrl = hasSecondTunnel && tunnelMakes && !mainMakes ? secondTokenUrl : mainTokenUrl;
  // M8: Show zone-specific detail only when it differs from the top-level check message.
  const zoneSaid = (zone: string) => {
    const raw = answer?.zones.find((z) => z.zone === zone && !z.writes)?.detail;
    if (!raw || raw === answer?.detail) return undefined;
    const translated = translateDetail(raw);
    return translated === topDetail ? undefined : translated;
  };

  return (
    <Sheet
      open
      onClose={onClose}
      title={
        editing
          ? t`DNS provider ${editing.name}`
          : rfc
            ? t`Connect RFC 2136`
            : rest
              ? t`Connect ${displayName}`
              : isHetzner
                ? t`Connect Hetzner DNS`
                : t`Connect Cloudflare`
      }
      footer={
        <>
          {editing ? (
            <Button variant="ghost" className="dns-remove" onClick={remove} {...mayPlan.off}>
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
      }
    >
      <div className="dns-sheet">
        {canReuseCloudToken ? (
          <Switch
            checked={effectiveUseCloudProject}
            onChange={(on) => {
              setUseCloudProject(on);
              if (on) setToken("");
              if (!editing) {
                setPicked(undefined);
                setDiscovered([]);
              }
            }}
            label={t`Use connected Hetzner Cloud token`}
          />
        ) : null}
        {rfc ? (
          <>
            <TextField
              mono
              label={t`Primary DNS server`}
              placeholder="ns1.example.com:53"
              value={server}
              onChange={(e) => setServer(e.target.value.trim())}
            />
            <TextField
              mono
              label={t`Zones`}
              placeholder="example.com, example.org"
              value={zoneText}
              onChange={(e) => {
                setZoneText(e.target.value);
                setPicked(
                  e.target.value
                    .toLowerCase()
                    .split(/[,\s]+/)
                    .filter(Boolean)
                    .map((z) => z.replace(/\.$/, ""))
                    .sort(),
                );
              }}
            />
            <TextField
              mono
              label={t`TSIG key name`}
              value={keyName}
              onChange={(e) => setKeyName(e.target.value.trim())}
            />
            <TextField
              mono
              type="password"
              autoComplete="off"
              label={t`TSIG secret`}
              value={token}
              placeholder={editing && !keyChanged ? t`Kept unless you paste one` : undefined}
              hint={keyChanged && !token ? t`Enter the secret again to change the key, server or zones.` : undefined}
              onChange={(e) => setToken(e.target.value.trim())}
            />
            <SelectField
              label={t`Algorithm`}
              value={algorithm}
              onChange={(e) => setAlgorithm(e.target.value)}
              options={["hmac-sha256", "hmac-sha384", "hmac-sha512"].map((value) => ({
                value,
                label: value.toUpperCase(),
              }))}
            />
            <Switch
              checked={allowPrivate}
              onChange={setAllowPrivate}
              label={t`Allow private addresses for this primary`}
            />
            <Policies zones={zones} keyName={keyName} />
          </>
        ) : aws ? (
          <>
            {editing?.awsPrincipal ? <code className="dns-sheet-said">{editing.awsPrincipal}</code> : null}
            <TextField
              mono
              label={t`Access key ID`}
              autoComplete="off"
              value={accessKeyId}
              placeholder={editing ? t`Kept unless you paste one` : undefined}
              onChange={(e) => {
                if (accessKeyId) setToken("");
                setAccessKeyId(e.target.value.trim());
                resetAWS();
              }}
            />
            <TextField
              mono
              label={t`Secret access key`}
              type="password"
              autoComplete="off"
              value={token}
              placeholder={editing && !accessKeyId ? t`Kept unless you paste one` : undefined}
              hint={t`Use an IAM user's key for the selected public zones.`}
              onChange={(e) => {
                setToken(e.target.value.trim());
                resetAWS();
              }}
            />
            {unlisted ? (
              <TextField
                mono
                label={t`Hosted zone IDs`}
                placeholder="Z0123456789, Z9876543210"
                value={zoneText}
                hint={t`This key can't list hosted zones.`}
                onChange={(e) => {
                  setZoneText(e.target.value);
                  setPicked(
                    e.target.value
                      .toUpperCase()
                      .split(/[,\s]+/)
                      .filter(Boolean)
                      .sort(),
                  );
                }}
              />
            ) : null}
            {hosted.length ? (
              <fieldset className="dns-zones">
                <legend>
                  <Trans>Public hosted zones</Trans>
                </legend>
                {hosted.map(({ zone, detail: id }) => (
                  <label key={id} className="dns-zone">
                    <input
                      type="checkbox"
                      checked={Boolean(keepAWS || picked?.includes(id))}
                      disabled={Boolean(keepAWS)}
                      onChange={(e) =>
                        setPicked(e.target.checked ? [...(picked ?? []), id].sort() : picked?.filter((x) => x !== id))
                      }
                    />
                    <span>
                      {zone} · {id}
                    </span>
                  </label>
                ))}
              </fieldset>
            ) : null}
            <Route53Policy ids={keepAWS ? hosted.map((z) => z.detail) : (picked ?? [])} />
          </>
        ) : effectiveUseCloudProject ? null : (
          <>
            <TextField
              label={t`API token`}
              mono
              type="password"
              autoComplete="off"
              value={token}
              placeholder={editing && !turningOffCloudReuse ? t`Kept unless you paste one` : undefined}
              hint={
                turningOffCloudReuse
                  ? t`Paste a Read & Write API token to stop reusing the Hetzner Cloud token.`
                  : isHetzner
                    ? t`A Read & Write API token from your Hetzner Cloud project.`
                    : isDesec
                      ? t`Restricted to A, AAAA and TXT writes in its domains, without token management.`
                      : rest
                        ? t`A custom token with domain read and update.`
                        : t`Zone:Read and DNS:Edit; Tunnel:Edit to publish through tunnels.`
              }
              onChange={(event) => {
                setToken(event.target.value.trim());
                if (!editing) {
                  setPicked(undefined);
                  setUnlisted(false);
                  setDiscovered([]);
                }
              }}
            />
            <a href={tokenUrl} target="_blank" rel="noreferrer" className="cp-link">
              {isHetzner ? (
                <Trans>Make a token in Hetzner Console</Trans>
              ) : rest ? (
                t`Make a token at ${displayName}`
              ) : (
                <Trans>Make a token at Cloudflare</Trans>
              )}
            </a>
            {rest && (editing || unlisted) ? (
              <TextField
                mono
                label={t`Zones`}
                placeholder="example.com, example.org"
                value={zoneText}
                hint={
                  keyChanged && !token
                    ? t`Enter the token again to change the zones.`
                    : unlisted
                      ? t`${displayName} doesn't list this token's domains.`
                      : undefined
                }
                onChange={(e) => {
                  setZoneText(e.target.value);
                  setPicked(
                    e.target.value
                      .toLowerCase()
                      .split(/[,\s]+/)
                      .filter(Boolean)
                      .map((z) => z.replace(/\.$/, ""))
                      .sort(),
                  );
                }}
              />
            ) : null}
          </>
        )}
        <div className="dns-sheet-check" aria-live="polite">
          {checking || answer ? (
            <div className="dns-sheet-status">
              {checking ? (
                <StatusBadge status="deploying" label={t`Checking`} labelIsState />
              ) : answer ? (
                <StatusBadge status={stateStatus(answer)} label={stateLabel(answer)} labelIsState />
              ) : null}
              {canCheckAgain ? (
                <button type="button" className="domain-step-act" onClick={checkAgain}>
                  <Trans>Check again</Trans>
                </button>
              ) : null}
            </div>
          ) : null}
          {rfc &&
            !checking &&
            answer?.scope.map((c) =>
              c.operation === "read" ? null : (
                <div className="dns-sheet-status" key={c.zone + c.type + c.operation}>
                  <code>
                    {c.zone} · {c.type}
                  </code>
                  <StatusBadge
                    status={
                      c.state === DnsScopeCheck_State.HAS
                        ? "healthy"
                        : c.state === DnsScopeCheck_State.LACKS
                          ? "down"
                          : "unknown"
                    }
                    label={
                      c.operation === "add"
                        ? t`Adding records unconfirmed`
                        : c.state === DnsScopeCheck_State.HAS
                          ? t`Empty deletion accepted`
                          : c.state === DnsScopeCheck_State.LACKS
                            ? t`Empty deletion refused`
                            : t`Deletion unconfirmed`
                    }
                    labelIsState
                  />
                </div>
              ),
            )}
          {rest && !checking && answer && answer.scope.length > 0 ? (
            <RestScope answer={answer} provider={displayName} />
          ) : null}
          {aws && answer?.makesTokens && !checking ? (
            <Callout tone="critical" title={t`An AWS root key has full account access`}>
              <Trans>Dockwell won't use it. Use an IAM user's access key instead.</Trans>
            </Callout>
          ) : topDetail && !(rest && unlisted && zones.length === 0) ? (
            <p className="dns-sheet-said">{topDetail}</p>
          ) : null}
          {showCloudflareCaps ? (
            <CloudflareCapabilities
              answer={answer}
              fallbackUrl={mainTokenUrl}
              hasSecondTunnel={hasSecondTunnel}
              typingSecondTunnel={tunnelToken !== ""}
            />
          ) : null}
          {!checking && !showCloudflareCaps && dnsLacks?.fixUrl ? (
            <p className="dns-sheet-said">
              <a href={dnsLacks.fixUrl} target="_blank" rel="noreferrer" className="cp-link">
                {t`Fix token rights at ${displayName}`}
              </a>
            </p>
          ) : null}
          {!aws && answer?.makesTokens && !checking ? (
            <Callout
              tone="warning"
              title={
                hasSecondTunnel && mainMakes && tunnelMakes
                  ? t`Both tokens can make other tokens`
                  : hasSecondTunnel && tunnelMakes
                    ? t`The tunnels' token can make other tokens`
                    : hasSecondTunnel
                      ? t`The main token can make other tokens`
                      : t`This token can make other tokens`
              }
              actions={
                <a href={narrowTokenUrl} target="_blank" rel="noreferrer" className="dw-btn dw-btn-ghost dw-btn-sm">
                  <Trans>Make a narrower one</Trans>
                </a>
              }
            >
              {isDesec ? (
                <Trans>Use a deSEC token without perm_manage_tokens.</Trans>
              ) : (
                <Trans>Use a scoped token without API Tokens write or other credential-making rights.</Trans>
              )}
            </Callout>
          ) : null}
          {wider ? (
            <p className="dns-sheet-said">
              {t`The token reaches ${answer?.reaches.length ?? 0} zones.`}
              {isHetzner ? null : (
                <>
                  {" "}
                  <a href={mainTokenUrl} target="_blank" rel="noreferrer" className="cp-link">
                    <Trans>Scope it to these zones</Trans>
                  </a>
                </>
              )}
            </p>
          ) : null}
        </div>
        {!aws && !rfc && !(rest && (editing || unlisted)) && offered.length > 0 ? (
          <fieldset className="dns-zones">
            <legend>{t`Zones`}</legend>
            {offered.map((zone) => {
              const detail = zoneSaid(zone);
              const detailId = detail ? `${zoneIdPrefix}-${zone}` : undefined;
              return (
                <div key={zone} className="dns-zone-item">
                  <label className="dns-zone">
                    <input
                      type="checkbox"
                      checked={zones.includes(zone)}
                      aria-describedby={detailId}
                      onChange={(event) =>
                        setPicked(event.target.checked ? [...zones, zone].sort() : zones.filter((z) => z !== zone))
                      }
                    />
                    <span>{zone}</span>
                  </label>
                  {detail ? (
                    <span id={detailId} className="dns-zone-said">
                      {detail}
                    </span>
                  ) : null}
                </div>
              );
            })}
          </fieldset>
        ) : null}
        <Switch checked={!everyProject} onChange={(on) => setEveryProject(!on)} label={t`Only some projects`} />
        {!everyProject ? (
          <fieldset className="dns-zones">
            <legend>{t`Projects`}</legend>
            {projects.map(({ id, label }) => (
              <label key={id} className="dns-zone">
                <input
                  type="checkbox"
                  checked={selected.includes(id)}
                  onChange={(event) =>
                    setSelected(event.target.checked ? [...selected, id] : selected.filter((p) => p !== id))
                  }
                />
                <span>{label}</span>
              </label>
            ))}
          </fieldset>
        ) : null}
        {reachReady ? null : (
          <p className="dns-sheet-said">
            <Trans>Pick a project, or serve every project.</Trans>
          </p>
        )}
        {failure ? (
          <Callout tone="critical" title={t`Not checked`}>
            {failure}
          </Callout>
        ) : null}
        {!editing || (!rfc && !rest && !isHetzner) ? (
          <Advanced
            summary={
              !editing
                ? tunnelToken
                  ? t`Named ${name} · Second token for tunnels`
                  : t`Named ${name}`
                : clearTunnelToken
                  ? t`Using the main API token for tunnels`
                  : tunnelToken || editing.tunnelApiTokenSet
                    ? t`Second token for tunnels`
                    : t`One token for DNS and tunnels`
            }
          >
            <div className="dns-sheet-advanced">
              {editing ? null : (
                <TextField
                  label={t`Name`}
                  mono
                  value={name}
                  hint={t`What a certificate names it by, in the CLI.`}
                  onChange={(event) => setTypedName(event.target.value)}
                />
              )}
              {rfc || rest || isHetzner ? null : (
                <>
                  <TextField
                    label={t`Tunnel API token (optional)`}
                    mono
                    type="password"
                    autoComplete="off"
                    value={tunnelToken}
                    placeholder={
                      editing?.tunnelApiTokenSet && !clearTunnelToken ? t`Kept unless you paste one` : undefined
                    }
                    hint={t`Separate token with Cloudflare Tunnel:Edit and User API Tokens:Read.`}
                    onChange={(event) => {
                      setTunnelToken(event.target.value.trim());
                      setClearTunnelToken(false);
                    }}
                  />
                  {editing?.tunnelApiTokenSet && tunnelToken === "" ? (
                    <Switch
                      checked={clearTunnelToken}
                      onChange={setClearTunnelToken}
                      label={t`Remove second token and use the main token for tunnels`}
                    />
                  ) : null}
                </>
              )}
            </div>
          </Advanced>
        ) : null}
      </div>
    </Sheet>
  );
}

/**
 * What a deSEC, DigitalOcean or Route 53 check proved in each zone (ADR 0143, section 4):
 * a TXT written and deleted at a fresh name, the rights that stay unknown, and
 * the provider's TTL floor where it's above a fleet record's 60 s.
 */
function RestScope({ answer, provider }: { answer: CheckDnsProviderResponse; provider: string }) {
  const { t } = useLingui();
  type Row = { zone: string; label: string; status: "healthy" | "down" | "unknown" };
  const rows: Row[] = [];
  const seen = new Set<string>();
  for (const c of answer.scope) {
    if (c.operation === "read") continue;
    const has = c.state === DnsScopeCheck_State.HAS;
    const lacks = c.state === DnsScopeCheck_State.LACKS;
    let label: string;
    if (provider === "Route 53" && c.nameScope === "random" && c.type === "TXT") {
      label =
        c.operation === "add"
          ? has
            ? t`Can add a test TXT record`
            : t`Can't add a test TXT record`
          : has
            ? t`Can delete the test TXT record`
            : t`Deletion unconfirmed`;
    } else if (c.operation === "add") {
      if (c.nameScope !== "random" && has) continue;
      label = has ? t`Can add records` : lacks ? t`Can't add records` : t`Adding A and AAAA unconfirmed`;
    } else if (c.operation === "delete") {
      label = has ? t`Can delete records` : lacks ? t`Can't delete records` : t`Deletion unconfirmed`;
    } else if (c.operation === "update") {
      if (has) continue;
      label = lacks ? t`Can't change TTLs` : t`Changing TTLs unconfirmed`;
    } else continue;
    const key = c.zone + label;
    if (seen.has(key)) continue;
    seen.add(key);
    rows.push({ zone: c.zone, label, status: has ? "healthy" : lacks ? "down" : "unknown" });
  }
  return (
    <>
      {rows.map((r) => (
        <div className="dns-sheet-status" key={r.zone + r.label}>
          <code>{r.zone}</code>
          <StatusBadge status={r.status} label={r.label} labelIsState />
        </div>
      ))}
      {answer.zones
        .filter((z) => z.minimumTtl > 60)
        .map((z) => {
          const zone = z.zone;
          const ttl = z.minimumTtl;
          return (
            <StateLine key={zone} status="degraded">
              {t`${provider} keeps ${zone}'s records for at least ${ttl} s, so a server that fails stays in some visitors' DNS that long.`}
            </StateLine>
          );
        })}
    </>
  );
}

/**
 * Each right Cloudflare's live check read from the token's own record (ADR 0104,
 * section 6): DNS, tunnels (with account tunnel count), zone settings, and reading
 * its own rights, with Add it to this token wherever a right is missing.
 */
function CloudflareCapabilities({
  answer,
  fallbackUrl,
  hasSecondTunnel,
  typingSecondTunnel,
}: {
  answer: CheckDnsProviderResponse;
  fallbackUrl: string;
  hasSecondTunnel: boolean;
  typingSecondTunnel: boolean;
}) {
  const { t } = useLingui();
  const find = (cap: Capability) => answer.capabilities.find((c) => c.capability === cap);
  const own = find(Capability.OWN_RIGHTS);
  const dns = find(Capability.DNS);
  const tunnels = find(Capability.TUNNELS);
  const zoneSettings = find(Capability.ZONE_SETTINGS);
  const ownMissing = own !== undefined && own.state !== CapabilityState.HAS;
  const ownIsAccount = Boolean(
    (own?.fixUrl || answer.tokenUrl) && (own?.fixUrl || answer.tokenUrl) !== CLOUDFLARE_TOKENS,
  );
  const tunnelCount = answer.tunnels;
  const showDnsRow =
    dns !== undefined && !(answer.state === DnsProviderState.WRITES && dns.state === CapabilityState.HAS);
  const fixLink = (url: string | undefined, label?: string) => (
    <a className="domain-step-act" href={url || fallbackUrl} target="_blank" rel="noreferrer">
      {label ?? t`Add it to this token`}
    </a>
  );
  return (
    <ul className="dns-sheet-caps" aria-label={t`Token permissions`}>
      {ownMissing ? (
        <li>
          <StateLine status="degraded" action={fixLink(own.fixUrl)}>
            {hasSecondTunnel
              ? ownIsAccount
                ? t`Main token: can't check its rights (add Account API Tokens:Read)`
                : t`Main token: can't check its rights (add User API Tokens:Read)`
              : ownIsAccount
                ? t`Can't check this token's rights (add Account API Tokens:Read)`
                : t`Can't check this token's rights (add User API Tokens:Read)`}
          </StateLine>
        </li>
      ) : null}
      {showDnsRow ? (
        <li>
          {dns.state === CapabilityState.HAS ? (
            <StateLine status="healthy">
              <Trans>Can write DNS</Trans>
            </StateLine>
          ) : dns.state === CapabilityState.LACKS ? (
            <StateLine status="down" action={fixLink(dns.fixUrl)}>
              {hasSecondTunnel ? <Trans>Main token lacks DNS edit</Trans> : <Trans>The token lacks DNS edit</Trans>}
            </StateLine>
          ) : (
            <StateLine status="unknown" action={ownMissing ? undefined : fixLink(dns.fixUrl)}>
              {hasSecondTunnel ? <Trans>Main token: can't check DNS edit</Trans> : <Trans>DNS edit: can't check</Trans>}
            </StateLine>
          )}
        </li>
      ) : null}
      {tunnels ? (
        <li>
          {tunnels.state === CapabilityState.HAS ? (
            <StateLine status="healthy">
              {hasSecondTunnel
                ? tunnelCount === 1
                  ? t`Tunnels token can publish through tunnels · 1 tunnel in account`
                  : tunnelCount > 1
                    ? t`Tunnels token can publish through tunnels · ${tunnelCount} tunnels in account`
                    : t`Tunnels token can publish through tunnels`
                : tunnelCount === 1
                  ? t`Can publish through tunnels · 1 tunnel in account`
                  : tunnelCount > 1
                    ? t`Can publish through tunnels · ${tunnelCount} tunnels in account`
                    : t`Can publish through tunnels`}
            </StateLine>
          ) : tunnels.state === CapabilityState.LACKS ? (
            hasSecondTunnel ? (
              answer.tunnelTokenVerified ? (
                <StateLine status={typingSecondTunnel ? "down" : "degraded"} action={fixLink(tunnels.fixUrl)}>
                  <Trans>
                    Tunnels token lacks Cloudflare Tunnel:Edit, so Dockwell can't publish through tunnels. Add
                    Cloudflare Tunnel:Edit to it, or leave it blank.
                  </Trans>
                </StateLine>
              ) : (
                <StateLine
                  status="down"
                  action={fixLink(tunnels.fixUrl || CLOUDFLARE_TOKENS, t`Open Cloudflare tokens`)}
                >
                  <Trans>
                    Tunnels token is wrong or revoked, so Dockwell can't publish through tunnels. Paste a valid token
                    with Cloudflare Tunnel:Edit, or leave it blank.
                  </Trans>
                </StateLine>
              )
            ) : (
              <StateLine status="degraded" action={fixLink(tunnels.fixUrl)}>
                <Trans>Can't publish through tunnels: the token lacks Cloudflare Tunnel edit</Trans>
              </StateLine>
            )
          ) : hasSecondTunnel ? (
            answer.tunnelTokenVerified ? (
              <StateLine status="unknown" action={fixLink(tunnels.fixUrl)}>
                {tunnelCount === 1
                  ? t`Tunnels token: can't check edit rights (1 tunnel visible)`
                  : tunnelCount > 1
                    ? t`Tunnels token: can't check edit rights (${tunnelCount} tunnels visible)`
                    : t`Tunnels token: can't check edit rights`}
              </StateLine>
            ) : (
              <StateLine status="unknown">
                <Trans>
                  Couldn't verify the tunnels' token at Cloudflare, so its rights aren't known. Check again in a moment.
                </Trans>
              </StateLine>
            )
          ) : (
            <StateLine status="unknown" action={ownMissing ? undefined : fixLink(tunnels.fixUrl)}>
              {tunnelCount === 1
                ? t`Tunnels: can't check edit rights (1 tunnel visible)`
                : tunnelCount > 1
                  ? t`Tunnels: can't check edit rights (${tunnelCount} tunnels visible)`
                  : t`Tunnels: can't check edit rights`}
            </StateLine>
          )}
        </li>
      ) : null}
      {zoneSettings ? (
        <li>
          {zoneSettings.state === CapabilityState.HAS ? (
            <StateLine status="healthy">
              <Trans>Reads zone settings</Trans>
            </StateLine>
          ) : zoneSettings.state === CapabilityState.LACKS ? (
            <StateLine status="degraded" action={fixLink(zoneSettings.fixUrl)}>
              {hasSecondTunnel ? (
                <Trans>Main token lacks Zone Settings read</Trans>
              ) : (
                <Trans>The token lacks Zone Settings read</Trans>
              )}
            </StateLine>
          ) : (
            <StateLine status="unknown" action={ownMissing ? undefined : fixLink(zoneSettings.fixUrl)}>
              {hasSecondTunnel ? (
                <Trans>Main token: can't check zone settings</Trans>
              ) : (
                <Trans>Zone settings: can't check</Trans>
              )}
            </StateLine>
          )}
        </li>
      ) : null}
      {own && !ownMissing ? (
        <li>
          <StateLine status="healthy">
            {hasSecondTunnel ? <Trans>Main token checks its own rights</Trans> : <Trans>Checks its own rights</Trans>}
          </StateLine>
        </li>
      ) : null}
    </ul>
  );
}
