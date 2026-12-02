// SPDX-License-Identifier: AGPL-3.0-only

/** The most characters a server's name has: a DNS label's (ADR 0128). */
export const LONGEST_SERVER_NAME = 63;

/**
 * What a name typed for a server reads as, as it's typed: lowercase, with a space,
 * an underscore or a dot as a hyphen, as a hostname becomes a name at join.
 */
export function typedServerName(value: string): string {
  return value.toLowerCase().replace(/[\s_.]/g, "-");
}

/** Why a name can't be a server's, by the rules a name given at join follows, or nothing. */
export type ServerNameProblem =
  | { kind: "empty" }
  | { kind: "long"; length: number }
  | { kind: "character"; character: string }
  | { kind: "edge" }
  | { kind: "double" }
  | { kind: "taken"; next: string };

/**
 * Checks a name for the server `self` against the rules the control plane keeps and
 * the names the rest of the fleet has, as the person types, so nothing waits for Save.
 * The control plane checks it again, as another server may have taken it since.
 */
export function serverNameProblem(
  name: string,
  fleet: readonly { id: string; name: string }[],
  self: string,
): ServerNameProblem | undefined {
  const typed = name.trim().toLowerCase();
  if (typed === "") return { kind: "empty" };
  if (typed.length > LONGEST_SERVER_NAME) return { kind: "long", length: typed.length };
  const odd = [...typed].find((c) => !/[a-z0-9-]/.test(c));
  if (odd !== undefined) return { kind: "character", character: odd };
  if (typed.startsWith("-") || typed.endsWith("-")) return { kind: "edge" };
  if (typed.includes("--")) return { kind: "double" };
  const taken = new Set(fleet.filter((s) => s.id !== self).map((s) => s.name));
  // What it offers instead is no name in the fleet, its own included, as that would change nothing.
  if (taken.has(typed)) return { kind: "taken", next: nextFreeServerName(typed, new Set(fleet.map((s) => s.name))) };
  return undefined;
}

/**
 * The first of name-2, name-3 and on that no server has, as a join names a second
 * server. A number the name ends in is its own, as in node-24, unless it's a join's
 * suffix on a name in the fleet, as web-2 is beside web: so node-24 offers node-24-2,
 * and web-2 offers web-3.
 */
export function nextFreeServerName(name: string, taken: ReadonlySet<string>): string {
  const stem = name.replace(/-\d+$/, "");
  const base = stem !== name && taken.has(stem) ? stem : name;
  for (let n = 2; ; n++) {
    const suffix = `-${n}`;
    const candidate = base.slice(0, LONGEST_SERVER_NAME - suffix.length).replace(/-+$/, "") + suffix;
    if (!taken.has(candidate)) return candidate;
  }
}
