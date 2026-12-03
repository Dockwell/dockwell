// SPDX-License-Identifier: AGPL-3.0-only

import type { MeshPathEvidence } from "@dockwell/api";
import { useLingui } from "@lingui/react/macro";

import { useMeshWords } from "../servers/meshWords";

/** A private network path that changed between two servers, in words: what, where to, and what the tests found. */
export interface MeshPathChange {
  /** The fact: "web-1 and web-2 moved from Dockwell relay to Public IPv4". */
  title: string;
  /** Its endpoints, before and after: "From 198.51.100.23:51821 to 198.51.100.7:51820 and 198.51.100.8:51820". */
  endpoints: string;
  /** Each test that chose it, a line each. */
  evidence: string[];
}

/**
 * Says a path the control plane moved two servers to (ADR 0127), as the plan
 * sheet and Activity both show it: one sentence, the endpoints it left and took,
 * and the tests it went by.
 */
export function useMeshPathChange(): (path: MeshPathEvidence) => MeshPathChange {
  const { t, i18n } = useLingui();
  const mesh = useMeshWords();
  const list = (items: readonly string[]) =>
    new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(items);
  return (path) => {
    const { firstServer: a, secondServer: b, relayServer: relay } = path;
    const kind = mesh.path(path.kind);
    const after = path.kind === "relay" && relay ? t`${kind} through ${relay}` : kind;
    let title: string;
    if (!path.previousKind) title = t`${a} and ${b} now connect over ${after}`;
    else if (path.previousKind === path.kind && path.kind === "relay" && relay)
      title = t`${a} and ${b} moved to a Dockwell relay endpoint on ${relay}`;
    else if (path.previousKind === path.kind) title = t`${a} and ${b} moved to another ${kind} endpoint`;
    else {
      const before = mesh.path(path.previousKind);
      title = t`${a} and ${b} moved from ${before} to ${after}`;
    }
    const was = list(path.previousEndpoints);
    const now = list(path.endpoints);
    const endpoints = was && now ? t`From ${was} to ${now}` : now ? t`Now ${now}` : "";
    return { title, endpoints, evidence: path.tests.map(mesh.evidence) };
  };
}
