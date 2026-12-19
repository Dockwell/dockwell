// SPDX-License-Identifier: AGPL-3.0-only

import type { MessageInitShape } from "@bufbuild/protobuf";
import { useQuery } from "@connectrpc/connect-query";
import { type DnsProviderInfo, DomainService, type EditSchema } from "@dockwell/api";
import { useLingui } from "@lingui/react/macro";

import type { Opening } from "../changes/ChangeSheet";

/** Where a Cloudflare API token is made. */
export const CLOUDFLARE_TOKENS = "https://dash.cloudflare.com/profile/api-tokens";

/** Where a Hetzner Cloud project API token is made. */
export const HETZNER_TOKENS = "https://console.hetzner.cloud/";

/** Where a deSEC token is made. */
export const DESEC_TOKENS = "https://desec.io/tokens";

/** Where a DigitalOcean API token is made. */
export const DIGITALOCEAN_TOKENS = "https://cloud.digitalocean.com/account/api/tokens";

export type DnsProviderKind = "cloudflare" | "hetzner" | "rfc2136" | "desec" | "digitalocean" | "route53";

/** Providers whose writes all go through the guarded interface (ADR 0143). */
export function isGuardedKind(kind?: string): boolean {
  return kind === "rfc2136" || kind === "desec" || kind === "digitalocean" || kind === "route53";
}

/** Human-facing DNS provider name for sentences ("at Hetzner", "at Cloudflare"). */
export function providerDisplayName(kind?: string): string {
  switch (kind) {
    case "hetzner":
      return "Hetzner";
    case "rfc2136":
      return "RFC 2136";
    case "desec":
      return "deSEC";
    case "route53":
      return "Route 53";
    case "digitalocean":
      return "DigitalOcean";
    case "":
    case undefined:
    case "cloudflare":
      return "Cloudflare";
    default:
      return kind;
  }
}

/** Card and panel heading for a DNS provider ("Hetzner DNS", "Cloudflare"). */
export function providerCardName(kind?: string): string {
  switch (kind) {
    case "hetzner":
      return "Hetzner DNS";
    case "rfc2136":
      return "RFC 2136";
    case "desec":
      return "deSEC";
    case "route53":
      return "Route 53";
    case "digitalocean":
      return "DigitalOcean";
    case "":
    case undefined:
    case "cloudflare":
      return "Cloudflare";
    default:
      return kind;
  }
}

/** The DNS providers an admin connected, by name and zones (ADR 0088). Pass projectId to scope candidates to one project (C10). */
export function useDnsProviders(enabled = true, projectId?: string) {
  return useQuery(DomainService.method.listDnsProviders, projectId ? { projectId } : {}, {
    enabled,
    staleTime: 30_000,
  });
}

/** A provider's name, not yet taken: the provider's own, then numbered. */
export function freeProviderName(base: string, taken: readonly DnsProviderInfo[]): string {
  const names = new Set(taken.map((p) => p.name));
  if (!names.has(base)) return base;
  for (let i = 2; ; i++) if (!names.has(`${base}-${i}`)) return `${base}-${i}`;
}

/** Carries the whole public spec into a provider edit. The server keeps its tokens. */
export function dnsProviderEdit(
  provider: DnsProviderInfo,
  update: {
    everyProject?: boolean;
    projects?: string[];
    strictZones?: string[];
    putBack?: string[];
    useCloudProject?: boolean;
  },
): MessageInitShape<typeof EditSchema> {
  return {
    resource: { kind: "dns.provider", name: provider.name },
    baseRevision: provider.revision,
    spec: {
      kind: {
        case: "dnsProvider",
        value: {
          provider: provider.provider || "cloudflare",
          zones: provider.zones,
          ...(provider.provider === "rfc2136"
            ? {
                rfc2136: {
                  server: provider.rfc2136Server,
                  keyName: provider.rfc2136KeyName,
                  algorithm: provider.rfc2136Algorithm,
                  allowPrivate: provider.allowPrivate,
                },
              }
            : {}),
          projects: provider.projects,
          everyProject: provider.everyProject,
          strictZones: provider.strictZones,
          useCloudProject: provider.useCloudProject,
          ...update,
        },
      },
    },
  };
}

/** Adds a project to the provider's existing reach through a plan. */
export function useProviderAccessPlan() {
  const { t } = useLingui();
  return (provider: DnsProviderInfo, project: string, onClose: Opening["onClose"]): Opening => {
    const name = provider.name;
    return {
      kind: "propose",
      summary: t`Use ${name} in this project`,
      edits: [dnsProviderEdit(provider, { projects: [...new Set([...provider.projects, project])] })],
      onClose,
    };
  };
}
