// SPDX-License-Identifier: AGPL-3.0-only

import { plural } from "@lingui/core/macro";
import type { ReactNode } from "react";

import { useFleetView } from "../servers/useFleet";

/** Holds the subtitle's single line while a list loads so the page doesn't jump when data arrives (#1073, L1). */
export const PENDING_LEAD: ReactNode = <span aria-hidden="true">&nbsp;</span>;

export type ListCountKind =
  | "apps"
  | "websites"
  | "databases"
  | "connections"
  | "domains"
  | "backups"
  | "tasks"
  | "projects";

/**
 * Shared count phrase for list page subtitles (#1073, M6).
 *
 * With one server (when `onServer` is enabled or a single server name is passed):
 * "<count> <things> on <server>" (e.g. "0 apps on web-1", "0 websites on web-1").
 * On a fleet or for install-wide lists: "<count> <things>".
 */
export function useListCount(
  kind: ListCountKind,
  count: number,
  options: { onServer?: boolean; server?: string } = {},
): string {
  const { only, fleet } = useFleetView();
  const where = fleet ? undefined : (options.server ?? (options.onServer ? only?.name : undefined));
  switch (kind) {
    case "apps":
      return where
        ? plural(count, { one: `# app on ${where}`, other: `# apps on ${where}` })
        : plural(count, { one: "# app", other: "# apps" });
    case "websites":
      return where
        ? plural(count, { one: `# website on ${where}`, other: `# websites on ${where}` })
        : plural(count, { one: "# website", other: "# websites" });
    case "databases":
      return where
        ? plural(count, { one: `# database on ${where}`, other: `# databases on ${where}` })
        : plural(count, { one: "# database", other: "# databases" });
    case "connections":
      return where
        ? plural(count, { one: `# connection on ${where}`, other: `# connections on ${where}` })
        : plural(count, { one: "# connection", other: "# connections" });
    case "domains":
      return where
        ? plural(count, { one: `# domain on ${where}`, other: `# domains on ${where}` })
        : plural(count, { one: "# domain", other: "# domains" });
    case "backups":
      return where
        ? plural(count, { one: `# backup on ${where}`, other: `# backups on ${where}` })
        : plural(count, { one: "# backup", other: "# backups" });
    case "tasks":
      return where
        ? plural(count, { one: `# task on ${where}`, other: `# tasks on ${where}` })
        : plural(count, { one: "# task", other: "# tasks" });
    case "projects":
      return where
        ? plural(count, { one: `# project on ${where}`, other: `# projects on ${where}` })
        : plural(count, { one: "# project", other: "# projects" });
  }
}
