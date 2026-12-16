// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { ServerSshSchema } from "@dockwell/api";
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "vitest";
import { authState } from "../../test/auth";
import { renderWithApi } from "../../test/render";
import { aServer } from "../../test/servers";
import { SshActions } from "./SshTools";

it.each(["retry", "release"])("offers %s for a held removal and explains how to remove a key", async (action) => {
  const user = userEvent.setup();
  let heldChange = "chg_failed";
  const manage = vi.fn(() => {
    heldChange = "";
    return {};
  });
  const router = createRouter({
    history: createMemoryHistory({ initialEntries: ["/"] }),
    routeTree: createRootRoute({
      component: () => (
        <SshActions server={aServer({ id: "srv_1", name: "web" })} ssh={create(ServerSshSchema)} onChanged={() => {}} />
      ),
    }),
  });
  renderWithApi(<RouterProvider router={router} />, {
    auth: { getAuthState: () => authState() },
    firewall: {
      listServerSshKeys: () => ({
        accounts: ["deploy"],
        heldChange,
        keys: [{ fingerprint: "old" }, { fingerprint: "kept" }],
      }),
    },
    changes: {
      getChange: () => ({ change: { id: heldChange, summary: "Replace deploy key" } }),
      manageSshKeyRotation: manage,
    },
  });
  await user.click(await screen.findByRole("button", { name: "Keys" }));
  await user.selectOptions(
    await screen.findByRole("combobox", { name: "Account" }),
    await screen.findByRole("option", { name: "deploy" }),
  );
  expect(await screen.findByRole("link", { name: "Replace deploy key" })).toHaveAttribute(
    "href",
    "/changes/chg_failed",
  );
  expect(screen.queryByText(/chg_failed/)).not.toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: action === "retry" ? "Retry" : "Release" }));
  await waitFor(() =>
    expect(manage).toHaveBeenCalledWith(
      expect.objectContaining({ action, serverId: "srv_1", id: "chg_failed" }),
      expect.anything(),
    ),
  );
  expect(await screen.findByText(/Choose an unrestricted key to keep before/)).toBeVisible();
  for (const button of screen.getAllByRole("button", { name: "Remove key" })) expect(button).toBeDisabled();
});
