// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { LinkReachProblem, TrafficLinkHoldSchema } from "@dockwell/api";
import { screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { renderWithApi } from "../../test/render";
import { LinkHoldState } from "./LinkHold";

// What a held replica's line says: held out, kept by an ingress that reaches no other replica, or kept as
// every replica fails (ADR 0134).
describe("a replica held for its database link", () => {
  const hold = (passedOver: boolean, keptAlone: boolean) =>
    create(TrafficLinkHoldSchema, { database: "shared-db", problem: LinkReachProblem.NO_PATH, passedOver, keptAlone });

  it.each([
    [true, false, "Held out · can't reach shared-db"],
    [false, true, "Kept · an ingress reaches no other replica"],
    [false, false, "Kept · no replica reaches shared-db"],
  ])("passed over %s, kept alone %s, says %s", async (passedOver, keptAlone, words) => {
    renderWithApi(<LinkHoldState hold={hold(passedOver, keptAlone)} />, {});
    expect(await screen.findByText(words)).toBeInTheDocument();
  });
});
