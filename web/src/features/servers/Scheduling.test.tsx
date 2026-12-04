// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import type { HandlerContext } from "@connectrpc/connect";
import { PreviewServerLossResponseSchema, type Server, type WatchServersResponse } from "@dockwell/api";
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { anApp } from "../../test/apps";
import { quietWatch, renderWithApi } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { ChangeSheetProvider } from "../changes/ChangeSheet";
import { ServerLossPreview } from "./Scheduling";

const web2 = aServer({ id: "srv_2", name: "web-2" });
const fleet = [aServer({ id: "srv_1", name: "web-1" }), web2, aServer({ id: "srv_3", name: "web-3" })];

/** shop runs on web-2 alone; cache-1 runs nothing. */
const shop = anApp("shop", "nginx:1.27", {}, { deployments: [{ serverId: "srv_2", serverName: "web-2" }] });

function renderLoss(
  server: Server,
  answer: MessageInitShape<typeof PreviewServerLossResponseSchema> | (() => Promise<never>),
) {
  const root = createRootRoute({
    component: () => (
      <ChangeSheetProvider>
        <ServerLossPreview server={server} />
      </ChangeSheetProvider>
    ),
  });
  const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
  return renderWithApi(<RouterProvider router={router} />, {
    servers: {
      watchServers: async function* (req: unknown, ctx: HandlerContext): AsyncGenerator<WatchServersResponse> {
        for (const s of fleet) yield changed(s);
        yield snapshotComplete;
        yield* quietWatch(req, ctx);
      },
      previewServerLoss: typeof answer === "function" ? answer : () => create(PreviewServerLossResponseSchema, answer),
    },
    services: { listServices: () => ({ services: [shop] }) },
  });
}

describe("Server loss, in one line with its state (#1049, G3)", () => {
  it("says how many replicas move, and Preview shows where, in the reader's words", async () => {
    const user = userEvent.setup();
    renderLoss(web2, {
      candidates: [
        {
          serviceId: "svc_shop",
          serviceName: "shop",
          targets: [
            {
              serverId: "srv_3",
              serverName: "web-3",
              reason: "no replica of shop yet, 41% memory free, 80% CPU free",
              reasonCode: "new",
              reasonArgs: ["shop", "", "known", "", "41", "80"],
            },
          ],
        },
        { serviceId: "svc_db", serviceName: "db", pinned: true },
      ],
    });
    const panel = await screen.findByRole("region", { name: "Server loss" });
    expect(await within(panel).findByText("If web-2 goes down, 1 replica moves")).toBeVisible();
    await user.click(within(panel).getByRole("button", { name: "Preview" }));
    expect(within(panel).getByText(/no replica of shop yet, 41% memory free, 80% CPU free/)).toBeVisible();
    expect(within(panel).getByText("Pinned to this server")).toBeVisible();
    expect(within(panel).getByRole("button", { name: "Hide" })).toBeVisible();
  });

  it("isn't shown on a server that runs nothing, with nothing to rebalance and no pool (M2, N2)", async () => {
    renderLoss(aServer({ id: "srv_9", name: "cache-1" }), { candidates: [] });
    await new Promise((r) => setTimeout(r, 150));
    expect(screen.queryByRole("region", { name: "Server loss" })).toBeNull();
  });

  it("holds its place while the count reads, then says it (M2)", async () => {
    renderLoss(web2, () => new Promise<never>(() => {}));
    const panel = await screen.findByRole("region", { name: "Server loss" });
    // Its place is held by a line's skeleton, and the label is said once it's been a moment.
    expect(panel.querySelector('[aria-busy="true"]')).not.toBeNull();
    expect(await within(panel).findByText("Reading what would move if web-2 goes down")).toBeInTheDocument();
  });

  it("says what failing to read means, with Retry (M2)", async () => {
    renderLoss(web2, () => Promise.reject(new Error("unavailable")));
    const panel = await screen.findByRole("region", { name: "Server loss" });
    expect(
      await within(panel).findByText(
        "Couldn't read what would move if web-2 goes down. Replicas still follow the recovery policy.",
      ),
    ).toBeVisible();
    expect(within(panel).getByRole("button", { name: "Retry" })).toBeVisible();
  });

  it("keeps Rebalance on a server that runs nothing, where a replica could move to it (the re-check's N2)", async () => {
    renderLoss(aServer({ id: "srv_4", name: "web-4" }), { candidates: [], rebalanceServers: ["web-1", "web-4"] });
    const panel = await screen.findByRole("region", { name: "Server loss" });
    expect(await within(panel).findByRole("button", { name: "Rebalance" })).toBeVisible();
    // It runs nothing, so it says nothing of what would move.
    expect(panel).not.toHaveTextContent(/goes down/);
  });
});
