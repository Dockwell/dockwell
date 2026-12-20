// SPDX-License-Identifier: AGPL-3.0-only

import { createFileRoute } from "@tanstack/react-router";

import { IngressPage } from "../../features/domains/IngressPage";

/** The Ingress tab on Domains, in fleet mode (ADR 0144). */
export const Route = createFileRoute("/_shell/domains_/ingress")({
  component: IngressPage,
});
