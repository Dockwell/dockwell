// SPDX-License-Identifier: AGPL-3.0-only

import { type Plan, PlanAction, type PlanStep, ProviderAction, type ProviderStep } from "@dockwell/api";
import { useLingui } from "@lingui/react/macro";
import { formatDateTime } from "../../lib/format";

/** Whether a step is done, or still to do, for how its line reads. */
export type ProviderTense = "plan" | "done";

function isCloudStep(step: ProviderStep): boolean {
  switch (step.action) {
    case ProviderAction.CREATE_SERVER:
    case ProviderAction.WAIT_FOR_SERVER:
    case ProviderAction.DELETE_SERVER:
    case ProviderAction.CREATE_ENTRY:
    case ProviderAction.DELETE_ENTRY:
    case ProviderAction.DETACH_ENTRY_TARGET:
    case ProviderAction.RESOLVE_CREATE:
      return true;
    default:
      return false;
  }
}

/** Explicit provider kind from the step, with a legacy Cloudflare fallback for older plans (M5). */
export function providerKindOf(step: ProviderStep): string {
  if (step.providerKind) return step.providerKind;
  if (isCloudStep(step)) return "hetzner";
  return "cloudflare";
}

/**
 * What a step at a DNS or cloud provider does, in a line that says where it
 * runs (ADR 0104, section 10; ADR 0136): a DNS record, a tunnel's rule, a
 * zone's mode, or a cloud server/entry action.
 */
export function useProviderLine(): (p: ProviderStep, tense: ProviderTense, writes?: boolean) => string {
  const { t } = useLingui();
  return (p, tense, writes = true) => {
    const { name, target, to } = p;
    const done = tense === "done";
    const kind = providerKindOf(p);
    const providerName =
      kind === "hetzner"
        ? t`Hetzner`
        : kind === "digitalocean"
          ? t`DigitalOcean`
          : kind === "vultr"
            ? t`Vultr`
            : t`Cloudflare`;
    // A step that writes nothing lets go of what's there, or hands it over, as it is
    // (the review's B-M3).
    if (!writes) {
      switch (p.action) {
        case ProviderAction.DELETE_RECORD:
        case ProviderAction.TAKE_ON_RECORD:
          return done
            ? t`Left the DNS record for ${name} as it is at ${providerName}`
            : t`Leave the DNS record for ${name} as it is at ${providerName}`;
        case ProviderAction.REMOVE_RULE:
        case ProviderAction.KEEP_RULE:
          return done
            ? t`Left ${name} in the tunnel ${target} as it is`
            : t`Leave ${name} in the tunnel ${target} as it is`;
      }
    }
    switch (p.action) {
      case ProviderAction.RELEASE_DNS:
        return done ? t`Released DNS management for ${name}` : t`Release DNS management for ${name}`;
      case ProviderAction.CREATE_SERVER:
        return done ? t`Created ${name} at ${providerName}` : t`Create ${name} at ${providerName}`;
      case ProviderAction.WAIT_FOR_SERVER:
        return done ? t`${name} joined Dockwell` : t`Wait for ${name} to join Dockwell`;
      case ProviderAction.DELETE_SERVER:
        return done ? t`Deleted ${name} at ${providerName}` : t`Delete ${name} at ${providerName}`;
      case ProviderAction.RESOLVE_CREATE:
        return done
          ? t`Resolved ${name}'s lost create at ${providerName}`
          : t`Resolve ${name}'s lost create at ${providerName}`;
      case ProviderAction.CREATE_ENTRY:
        if (kind === "digitalocean")
          return done ? t`Created a reserved IP for ${name}` : t`Create a reserved IP for ${name}`;
        return done ? t`Created the Hetzner entry for ${name}` : t`Create the Hetzner entry for ${name}`;
      case ProviderAction.DELETE_ENTRY:
        if (kind === "digitalocean")
          return done ? t`Restored direct DNS for ${name}` : t`Restore direct DNS for ${name}`;
        return done ? t`Removed the Hetzner entry for ${name}` : t`Remove the Hetzner entry for ${name}`;
      case ProviderAction.DETACH_ENTRY_TARGET:
        if (kind === "digitalocean")
          return done ? t`Updated the reserved IP for ${name}` : t`Update the reserved IP for ${name}`;
        return done
          ? t`Removed the server from the Hetzner entry for ${name}`
          : t`Remove the server from the Hetzner entry for ${name}`;
      case ProviderAction.CREATE_RECORD:
        return done
          ? t`Wrote the DNS record for ${name} at ${providerName}`
          : t`Write the DNS record for ${name} at ${providerName}`;
      case ProviderAction.DELETE_RECORD:
        return done
          ? t`Removed the DNS record for ${name} at ${providerName}`
          : t`Remove the DNS record for ${name} at ${providerName}`;
      case ProviderAction.REPLACE_RECORD:
        return done
          ? t`Replaced the DNS record for ${name} at ${providerName}, keeping what was there`
          : t`Replace the DNS record for ${name} at ${providerName}, keeping what was there`;
      case ProviderAction.TAKE_ON_RECORD:
        return done
          ? t`Took on the DNS record for ${name}, made in ${providerName}`
          : t`Take on the DNS record for ${name}, made in ${providerName}`;
      case ProviderAction.RESTORE_RECORD:
        return done
          ? t`Put back the DNS record for ${name} at ${providerName}`
          : t`Put back the DNS record for ${name} at ${providerName}`;
      case ProviderAction.ADD_RULE:
        return done
          ? t`Added ${name} to the tunnel ${target} at Cloudflare`
          : t`Add ${name} to the tunnel ${target} at Cloudflare`;
      case ProviderAction.REMOVE_RULE:
        return done
          ? t`Removed ${name} from the tunnel ${target} at Cloudflare`
          : t`Remove ${name} from the tunnel ${target} at Cloudflare`;
      case ProviderAction.DNS_ADDRESS_STAYS:
        return t`${p.was} may stay published for ${name} at ${p.provider}`;
      case ProviderAction.MOVE_CERTIFICATE_PROOF:
        return done ? t`HTTPS for ${name} renews through ${to}` : t`Renew HTTPS for ${name} through ${to}`;
      case ProviderAction.TAKE_ON_RULE:
        return done
          ? t`Took on ${name} in the tunnel ${target}, made in Cloudflare`
          : t`Take on ${name} in the tunnel ${target}, made in Cloudflare`;
      case ProviderAction.MOVE_RULE:
        return done
          ? t`Moved ${name} in the tunnel ${target} to the server's proxy`
          : t`Move ${name} in the tunnel ${target} to the server's proxy`;
      case ProviderAction.KEEP_RULE:
        return done ? t`Kept ${name} in the tunnel ${target}` : t`Keep ${name} in the tunnel ${target}`;
      case ProviderAction.DISABLE_DNSSEC:
        return done
          ? t`Turned off DNSSEC for ${target} at ${providerName}`
          : t`Turn off DNSSEC for ${target} at ${providerName}`;
      case ProviderAction.SET_ZONE_MODE:
        return done ? t`Set ${name} to ${to} at Cloudflare` : t`Set ${name} to ${to} at Cloudflare`;
      case ProviderAction.RESTORE_RULE:
        return done ? t`Put back ${name} in the tunnel ${target}` : t`Put back ${name} in the tunnel ${target}`;
    }
    return done ? t`Wrote ${name} at ${providerName}` : t`Write ${name} at ${providerName}`;
  };
}

/** What a step at a provider finds and leaves, under its line: what's there now, what it writes, and what else it moves. */
export function ProviderMeta({ step }: { step: ProviderStep }) {
  const { t, i18n } = useLingui();
  const { was, to, routing } = step;
  if (step.action === ProviderAction.RELEASE_DNS) {
    const provider = step.provider;
    const expires = to ? formatDateTime(new Date(to), i18n.locale) : "";
    const confirmed = step.delegationConfirmedAt
      ? formatDateTime(new Date(step.delegationConfirmedAt), i18n.locale)
      : "";
    return (
      <span className="plan-step-meta">
        {was ? <span>{was}</span> : null}
        <span>{t`Existing records stay in place. Remove unhealthy or retired servers’ addresses at the providers.`}</span>
        {step.certificateUnverified && confirmed ? (
          <span className="plan-step-notice">
            {expires
              ? t`Dockwell can't read public DNS now. It last pointed at ${provider} on ${confirmed}, so the fleet certificate renews there, or HTTPS stops at ${expires}.`
              : t`Dockwell can't read public DNS now. It last pointed at ${provider} on ${confirmed}, so the fleet certificate renews there.`}
          </span>
        ) : step.certificateUnverified ? (
          <span className="plan-step-notice">
            {expires
              ? t`HTTPS stops at ${expires} unless the fleet certificate can renew through ${provider}. Check the DNS connection in Integrations and restore its nameservers at your registrar.`
              : t`Dockwell could not verify renewal through ${provider} and has no current fleet HTTPS certificate on record. Check the DNS connection in Integrations and restore its nameservers at your registrar.`}
          </span>
        ) : provider ? (
          <span>{t`Dockwell renews the fleet HTTPS certificate through ${provider}.`}</span>
        ) : null}
        {step.certificateUnverified && confirmed ? (
          <span>{t`If public DNS moved since, choose Renew through in Traffic path.`}</span>
        ) : null}
      </span>
    );
  }
  if (step.action === ProviderAction.MOVE_CERTIFICATE_PROOF) {
    return (
      <span className="plan-step-meta">{t`Renewed through ${was} until now. Nothing changes at either provider.`}</span>
    );
  }
  if (step.action === ProviderAction.DNS_ADDRESS_STAYS) {
    const provider = step.provider;
    return (
      <span className="plan-step-meta">{t`Remove the record at ${provider} to stop sending traffic to the departing server.`}</span>
    );
  }
  const zoneMode = step.action === ProviderAction.SET_ZONE_MODE;
  if (isCloudStep(step)) {
    return <span className="plan-step-meta">{to}</span>;
  }
  return (
    <span className="plan-step-meta">
      {was && !zoneMode ? <span>{t`Now ${was}`}</span> : null}
      {zoneMode && was ? <span>{t`From ${was}`}</span> : null}
      {to && !zoneMode && step.action !== ProviderAction.DELETE_RECORD ? <span>{t`Writes ${to}`}</span> : null}
      {/* What else moves is a notice where a rule stays for names made in Cloudflare; what stays as it went is a fact. */}
      {routing ? (
        <span className={step.action === ProviderAction.KEEP_RULE ? "plan-step-notice" : undefined}>{routing}</span>
      ) : null}
    </span>
  );
}

/**
 * Every step a plan takes at a provider, in the order they run, once each. A
 * fleet route that goes down to one server has its provider steps on each
 * server's plan, so the same step is said once (R4).
 */
export function providerStepsOf(plan: Plan | undefined): { step: ProviderStep; writes: boolean }[] {
  const seen = new Set<string>();
  return (plan?.servers ?? []).flatMap((s) =>
    s.steps.flatMap((st) => {
      const p = st.provider;
      if (!p) return [];
      const key = [p.action, p.provider, p.target, p.name, p.was, p.to, p.routing, writesAt(st)].join("\u0000");
      if (seen.has(key)) return [];
      seen.add(key);
      return [{ step: p, writes: writesAt(st) }];
    }),
  );
}

/** Whether a step at a provider writes there: one planned as no action lets go, or hands over. */
export function writesAt(step: PlanStep): boolean {
  return step.action !== PlanAction.NONE;
}

/**
 * A plan's steps at DNS or cloud providers, as its review shows them beside what changes: each with
 * where it runs, what's there now and what it writes, as the plan for one server shows
 * no steps of its own.
 */
export function CloudflareSteps({ plan }: { plan: Plan | undefined }) {
  const { t } = useLingui();
  const line = useProviderLine();
  const steps = providerStepsOf(plan);
  if (steps.length === 0) return null;
  // M5: Derive provider heading strictly from explicit providerKind (never name prefix).
  const kinds = [...new Set(steps.map(({ step }) => providerKindOf(step)))];
  const allHetzner = kinds.length === 1 && kinds[0] === "hetzner";
  const allDigitalOcean = kinds.length === 1 && kinds[0] === "digitalocean";
  const allVultr = kinds.length === 1 && kinds[0] === "vultr";
  const allCloud = steps.every(({ step }) => isCloudStep(step));
  const mixed = kinds.length > 1;
  const heading = mixed
    ? t`At DNS provider`
    : allDigitalOcean
      ? t`At DigitalOcean`
      : allVultr
        ? t`At Vultr`
        : allHetzner
          ? allCloud
            ? t`At Hetzner`
            : t`At Hetzner DNS`
          : t`At Cloudflare`;
  return (
    <section className="plan-section" aria-label={heading}>
      <h3 className="dw-text-label plan-heading">{heading}</h3>
      <ol className="plan-steps">
        {steps.map(({ step, writes }, i) => (
          // Two steps can share an action and a name, as an A and an AAAA record do.
          // biome-ignore lint/suspicious/noArrayIndexKey: the plan's order is the steps' own, and never moves.
          <li key={`${i}-${step.action}-${step.name}`} className="plan-step">
            <span className="plan-step-what">
              <span className="plan-step-line">{line(step, "plan", writes)}</span>
            </span>
            <ProviderMeta step={step} />
          </li>
        ))}
      </ol>
    </section>
  );
}
