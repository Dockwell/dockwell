// SPDX-License-Identifier: AGPL-3.0-only

/**
 * The actions a fleet action takes, each a plan method of its own (ADR 0094). Kept apart from
 * New fleet action's page, so the route reads its URL without loading the page and its plan sheet.
 */
export type ActionKind = "updates" | "unit" | "upgrade" | "docker" | "ssh" | "reboot";

const ACTION_KINDS: readonly ActionKind[] = ["updates", "unit", "upgrade", "docker", "ssh", "reboot"];

/** Whether a value from the URL names an action. */
export function isFleetActionKind(value: unknown): value is ActionKind {
  return typeof value === "string" && (ACTION_KINDS as readonly string[]).includes(value);
}

/** Which servers a fleet action targets, as its URL says: those picked on Servers, or a selector of their labels. */
export interface FleetActionSearch {
  /** The servers picked on Servers, by ID, with commas between. */
  servers?: string;
  /** A selector of their labels, such as "pool:web region:eu" (ADR 0091). */
  selector?: string;
  /** The action to start with, as Upgrade agent opens it with upgrade picked (#1049, B2). */
  action?: ActionKind;
  /** Choices from the CLI. The panel always asks for review before applying. */
  account?: string;
  key?: string;
  replace?: string;
  remove?: string;
  keep?: string;
  summary?: string;
  missing?: boolean;
  password?: boolean;
  version?: string;
  batch?: string;
  perPool?: string;
  drain?: boolean;
  pause?: string;
  noCanary?: boolean;
  keepGoing?: boolean;
}
