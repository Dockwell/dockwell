// SPDX-License-Identifier: AGPL-3.0-only

import { createFileRoute, useNavigate } from "@tanstack/react-router";

import {
  type ActivityKind,
  ActivityPage,
  type ActivitySearch,
  searchWithout,
} from "../../features/activity/ActivityPage";

import { readListSearch } from "../../features/shell/list";

const KINDS: readonly ActivityKind[] = ["changes", "servers", "fleet", "access", "health", "backups", "alerts"];

/** Reads Activity's filters from its URL, leaving out what isn't one. */
function readSearch(search: Record<string, unknown>): ActivitySearch {
  const out: ActivitySearch = readListSearch(search);
  const text = (key: string) => {
    const value = search[key];
    return typeof value === "string" && value !== "" ? value : undefined;
  };
  const kind = text("kind");
  if (kind && (KINDS as readonly string[]).includes(kind)) out.kind = kind as ActivityKind;
  for (const key of ["actor", "server", "resource", "event"] as const) {
    const value = text(key);
    if (value) out[key] = value;
  }
  // A time range, in milliseconds, as an incident's page links to what happened while it was open.
  const ms = (key: string) => {
    const value = Number(search[key]);
    return Number.isSafeInteger(value) && value > 0 ? value : undefined;
  };
  const from = ms("from");
  const to = ms("to");
  // A range that ends before it starts holds nothing, so it's left out, both ends: the router
  // keeps a key this leaves unset as the address had it, so it's set to undefined.
  const ordered = from === undefined || to === undefined || from <= to;
  Object.assign(out, { from: ordered ? from : undefined, to: ordered ? to : undefined });
  return out;
}

export const Route = createFileRoute("/_shell/activity")({
  validateSearch: readSearch,
  component: function Activity() {
    const search = Route.useSearch();
    const navigate = useNavigate();
    return (
      <ActivityPage
        search={search}
        onSearch={(next) => void navigate({ to: "/activity", search: searchWithout(next), replace: true })}
      />
    );
  },
});
