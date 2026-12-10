// SPDX-License-Identifier: AGPL-3.0-only

export type ProcessView = "processes" | "connections" | "services" | "containers";

export function readProcessView(value: unknown): ProcessView | undefined {
  return value === "processes" || value === "connections" || value === "services" || value === "containers"
    ? value
    : undefined;
}
