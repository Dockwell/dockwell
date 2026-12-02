// SPDX-License-Identifier: AGPL-3.0-only

import { Connection, PublicAddressSource, type RenameServerRequest, type WatchServersResponse } from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const hz1 = aServer({ id: "srv_1", name: "hz-1", controlServer: true });
const hz2 = aServer({ id: "srv_2", name: "hz-1-2" });

describe("Renaming a server from its page", () => {
  it("renames it from the header menu, and the page reads the new name as the fleet's stream says it", async () => {
    const user = userEvent.setup();
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz1), changed(hz2), snapshotComplete);
    const renameServer = vi.fn((req: RenameServerRequest) => {
      const renamed = aServer({ ...hz2, name: req.name });
      // As the control plane does, every watch hears of it at once.
      servers.push(changed(renamed));
      return { server: renamed };
    });
    renderAt("/servers/srv_2", { servers: { watchServers: servers.stream, renameServer } });
    await screen.findByRole("heading", { level: 1, name: "hz-1-2" });
    await user.click(await screen.findByRole("button", { name: "Actions for hz-1-2" }));
    await user.click(screen.getByRole("menuitem", { name: "Rename" }));
    const sheet = await screen.findByRole("dialog", { name: "Rename server" });
    // Which server, under the title, whole to a screen reader.
    expect(within(sheet).getByText("hz-1-2", { selector: ".dw-sr, .middle-name-head" })).toBeInTheDocument();
    const field = within(sheet).getByRole("textbox", { name: "Name" });
    await user.clear(field);
    await user.type(field, "hz-1");
    expect(within(sheet).getByText("Another server is named hz-1.")).toBeVisible();
    await user.clear(field);
    await user.type(field, "edge-1");
    await user.keyboard("{Enter}");
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Rename server" })).toBeNull());
    expect(renameServer).toHaveBeenCalledWith(
      expect.objectContaining({ id: "srv_2", name: "edge-1" }),
      expect.anything(),
    );
    expect(await screen.findByRole("heading", { level: 1, name: "edge-1" })).toBeVisible();
  });
});

describe("The server page's header menu", () => {
  it("holds what names and finds the server, then where the scheduler places, then what ends a run", async () => {
    const user = userEvent.setup();
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz1), changed(aServer({ ...hz2, cordoned: true })), snapshotComplete);
    renderAt("/servers/srv_2", { servers: { watchServers: servers.stream } });
    const heading = await screen.findByRole("heading", { level: 1, name: "hz-1-2" });
    // Its state is a tag in words beside its name, with the way back beside it, as a header has room for; the menu
    // has it too.
    const header = heading.closest(".server-page") as HTMLElement;
    expect(within(header).getByText("Cordoned")).toHaveClass("dw-tag-words");
    expect(within(header).getByRole("button", { name: "Uncordon hz-1-2" })).toBeVisible();
    await user.click(await screen.findByRole("button", { name: "Actions for hz-1-2" }));
    expect(screen.getAllByRole("menuitem").map((item) => item.textContent)).toEqual([
      "Rename",
      "Set public address",
      "Edit labels",
      "Drain",
      "Uncordon",
      "Reboot",
      "Remove from fleet",
    ]);
    await user.click(screen.getByRole("menuitem", { name: "Set public address" }));
    expect(await screen.findByRole("dialog", { name: "Set public address" })).toBeVisible();
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await user.click(screen.getByRole("button", { name: "Actions for hz-1-2" }));
    await user.click(screen.getByRole("menuitem", { name: "Edit labels" }));
    expect(await screen.findByRole("dialog", { name: "Server labels" })).toBeVisible();
  });
});

describe("The header menu's public address and scheduling", () => {
  it("says Change public address once one is known, and opens on the one someone set", async () => {
    const user = userEvent.setup();
    const servers = feed<WatchServersResponse>();
    const known = aServer({
      id: "srv_2",
      name: "hz-1-2",
      network: {
        ipv4: { address: "203.0.113.7", source: PublicAddressSource.ON_INTERFACE },
        ipv6: { address: "2001:db8::7", source: PublicAddressSource.SET_BY_PERSON },
      },
    });
    servers.push(changed(hz1), changed(known), snapshotComplete);
    renderAt("/servers/srv_2", { servers: { watchServers: servers.stream } });
    await screen.findByRole("heading", { level: 1, name: "hz-1-2" });
    await user.click(await screen.findByRole("button", { name: "Actions for hz-1-2" }));
    await user.click(screen.getByRole("menuitem", { name: "Change public address" }));
    const sheet = await screen.findByRole("dialog", { name: "Set public address" });
    expect(within(sheet).getByRole("textbox")).toHaveValue("2001:db8::7");
  });

  it("offers Cordon and Drain only for a server that takes part in placing, and Uncordon whatever its state", async () => {
    const user = userEvent.setup();
    const servers = feed<WatchServersResponse>();
    servers.push(
      changed(hz1),
      changed(aServer({ ...hz2, connection: Connection.PENDING })),
      changed(aServer({ id: "srv_3", name: "hz-3", connection: Connection.UNREACHABLE, cordoned: true })),
      snapshotComplete,
    );
    const view = renderAt("/servers/srv_2", { servers: { watchServers: servers.stream } });
    await screen.findByRole("heading", { level: 1, name: "hz-1-2" });
    await user.click(await screen.findByRole("button", { name: "Actions for hz-1-2" }));
    expect(screen.queryByRole("menuitem", { name: "Cordon" })).toBeNull();
    expect(screen.queryByRole("menuitem", { name: "Drain" })).toBeNull();
    view.unmount();

    const again = feed<WatchServersResponse>();
    again.push(
      changed(hz1),
      changed(aServer({ id: "srv_3", name: "hz-3", connection: Connection.UNREACHABLE, cordoned: true })),
      snapshotComplete,
    );
    renderAt("/servers/srv_3", { servers: { watchServers: again.stream } });
    await screen.findByRole("heading", { level: 1, name: "hz-3" });
    await user.click(await screen.findByRole("button", { name: "Actions for hz-3" }));
    expect(await screen.findByRole("menuitem", { name: "Uncordon" })).toBeVisible();
    expect(screen.queryByRole("menuitem", { name: "Drain" })).toBeNull();
  });
});
