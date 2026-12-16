// SPDX-License-Identifier: AGPL-3.0-only

import { createFileRoute } from "@tanstack/react-router";

import { GitHubAccountLinked } from "../../../features/auth/GitHubAccountPanel";

interface LinkedSearch {
  code: string;
  state: string;
}

/** Where GitHub redirects after a user authorizes linking their GitHub account (ADR 0139). */
export const Route = createFileRoute("/_shell/_settings/profile_/github/linked")({
  validateSearch: (search: Record<string, unknown>): LinkedSearch => ({
    code: typeof search["code"] === "string" ? search["code"] : "",
    state: typeof search["state"] === "string" ? search["state"] : "",
  }),
  component: function Linked() {
    const { code, state } = Route.useSearch();
    return <GitHubAccountLinked code={code} state={state} />;
  },
});
