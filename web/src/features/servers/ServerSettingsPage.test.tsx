// SPDX-License-Identifier: AGPL-3.0-only

import {
  ChangeState,
  Connection,
  type PlanHostToolboxRequest,
  PublicAddressSource,
  type RenameServerRequest,
  type WatchServersResponse,
} from "@dockwell/api";
import { PHONE_QUERY } from "@dockwell/ui";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const hz1 = aServer({ id: "srv_1", name: "hz-1", controlServer: true });
const hz2 = aServer({
  id: "srv_2",
  name: "hz-2",
  labels: { region: "eu", pool: "web" },
  network: {
    ipv4: { address: "203.0.113.7", source: PublicAddressSource.ON_INTERFACE },
    ipv6: { address: "2001:db8::7", source: PublicAddressSource.SET_BY_PERSON },
  },
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("Server Settings tab (#1073, I2)", () => {
  it("lists name, public address, labels and time zone in order, then host tools, reusing updates' time zone without calling GetHostToolbox", async () => {
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz1), changed(hz2), snapshotComplete);
    const getHostToolbox = vi.fn(() => ({
      status: { timeZone: "Europe/Amsterdam", timeZones: ["UTC", "Europe/Amsterdam", "Asia/Shanghai"] },
    }));
    const { container } = renderAt("/servers/srv_2/settings", {
      servers: { watchServers: servers.stream, getHostToolbox },
      updates: {
        getServerUpdates: () => ({
          updates: {
            automatic: {
              serverTimeZone: "Europe/Amsterdam",
              serverUtcOffsetSeconds: 3600,
            },
          },
        }),
      },
    });

    const settingsPanel = await screen.findByRole("region", { name: "Server settings" });
    await within(settingsPanel).findByText("Europe/Amsterdam");
    const terms = Array.from(settingsPanel.querySelectorAll("dt")).map((el) => el.textContent);
    expect(terms).toEqual(["Name", "Public address", "Labels", "Time zone"]);

    expect(settingsPanel).toHaveTextContent("hz-2");
    expect(settingsPanel).toHaveTextContent("203.0.113.7");
    expect(settingsPanel).toHaveTextContent("2001:db8::7");
    expect(settingsPanel).toHaveTextContent("region");
    expect(settingsPanel).toHaveTextContent("eu");
    expect(settingsPanel).toHaveTextContent("Europe/Amsterdam");
    expect(settingsPanel).toHaveTextContent("This server's clock");

    // Reuses what #857's GetServerUpdates already read, so GetHostToolbox isn't called to display time zone.
    expect(getHostToolbox).not.toHaveBeenCalled();

    const toolsPanel = await screen.findByRole("region", { name: "Host tools" });
    expect(within(toolsPanel).getByRole("link", { name: /Swap/ })).toHaveAttribute(
      "href",
      "/servers/srv_2/toolbox#swap",
    );
    expect(within(toolsPanel).getByRole("link", { name: /DNS and hosts/ })).toHaveAttribute(
      "href",
      "/servers/srv_2/toolbox#dns",
    );
    expect(within(toolsPanel).getByRole("link", { name: /SSH/ })).toHaveAttribute(
      "href",
      "/servers/srv_2/firewall#ssh",
    );
    expect(within(toolsPanel).getByRole("link", { name: /Hostname and time sync/ })).toHaveAttribute(
      "href",
      "/servers/srv_2/toolbox#identity",
    );
    expect(within(toolsPanel).getByRole("link", { name: /Host cleanup/ })).toHaveAttribute(
      "href",
      "/servers/srv_2/toolbox#cleanup",
    );
    expect(within(toolsPanel).getByRole("link", { name: /Background services/ })).toHaveAttribute(
      "href",
      "/servers/srv_2/toolbox#services",
    );

    await expectAccessible(container);
  });

  it("edits name, public address, labels and time zone in place through their sheets and plans time zone changes", async () => {
    const user = userEvent.setup();
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz1), changed(hz2), snapshotComplete);
    const renameServer = vi.fn((req: RenameServerRequest) => {
      const renamed = aServer({ ...hz2, name: req.name });
      servers.push(changed(renamed));
      return { server: renamed };
    });
    const getHostToolbox = vi.fn(() => ({
      status: { timeZone: "Europe/Amsterdam", timeZones: ["UTC", "Europe/Amsterdam", "Asia/Shanghai"] },
    }));
    const planHostToolbox = vi.fn((_req: PlanHostToolboxRequest) => ({
      change: {
        id: "chg_tz",
        summary: "Change time zone on hz-2",
        state: ChangeState.PLANNED,
      },
    }));

    renderAt("/servers/srv_2/settings", {
      servers: { watchServers: servers.stream, renameServer, getHostToolbox },
      updates: {
        getServerUpdates: () => ({
          updates: { automatic: { serverTimeZone: "Europe/Amsterdam", serverUtcOffsetSeconds: 3600 } },
        }),
      },
      changes: { planHostToolbox, discardChange: () => ({}) },
    });

    const settingsPanel = await screen.findByRole("region", { name: "Server settings" });

    // 1. Rename opens RenameServerSheet.
    await user.click(within(settingsPanel).getByRole("button", { name: "Rename" }));
    const renameDialog = await screen.findByRole("dialog", { name: "Rename server" });
    expect(renameDialog).toBeVisible();
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Rename server" })).toBeNull());

    // 2. Public address opens SetPublicAddressSheet prefilled with the person-set address.
    const addressRow = within(settingsPanel).getByText("Public address").closest(".server-settings-row") as HTMLElement;
    await user.click(within(addressRow).getByRole("button", { name: "Change" }));
    const addressDialog = await screen.findByRole("dialog", { name: "Set public address" });
    expect(within(addressDialog).getByRole("textbox")).toHaveValue("2001:db8::7");
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Set public address" })).toBeNull());

    // 3. Labels opens EditLabelsSheet.
    await user.click(within(settingsPanel).getByRole("button", { name: "Edit labels" }));
    expect(await screen.findByRole("dialog", { name: "Server labels" })).toBeVisible();
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Server labels" })).toBeNull());

    // 4. Time zone lazily loads timeZones from GetHostToolbox and submits PlanHostToolbox.
    expect(getHostToolbox).not.toHaveBeenCalled();
    await user.click(within(settingsPanel).getByRole("button", { name: "Change time zone" }));
    const tzDialog = await screen.findByRole("dialog", { name: "Time zone" });
    const select = await within(tzDialog).findByRole("combobox", { name: "Time zone" });
    expect(getHostToolbox).toHaveBeenCalledTimes(1);
    await user.selectOptions(select, "Asia/Shanghai");
    await user.click(within(tzDialog).getByRole("button", { name: "Review plan" }));
    await waitFor(() =>
      expect(planHostToolbox).toHaveBeenCalledWith(
        expect.objectContaining({
          serverId: "srv_2",
          operation: expect.objectContaining({
            operation: { case: "timeZone", value: "Asia/Shanghai" },
          }),
        }),
        expect.anything(),
      ),
    );
  });

  it("keeps Settings reachable on a phone from the System tab menu and keeps moved settings reachable from search", async () => {
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query === PHONE_QUERY || query === "(max-width: 1200px)",
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
    }));
    const user = userEvent.setup();
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz1), snapshotComplete);
    renderAt("/servers/srv_1", {
      servers: { watchServers: servers.stream },
      updates: {
        getServerUpdates: () => ({
          updates: { automatic: { serverTimeZone: "UTC", serverUtcOffsetSeconds: 0 } },
        }),
      },
    });

    // Phone reaches Settings through the System tab menu.
    await user.click(await screen.findByRole("button", { name: /^System/ }));
    await user.click(screen.getByRole("menuitem", { name: "Settings" }));
    expect(await screen.findByRole("region", { name: "Server settings" })).toBeVisible();

    // Moved settings (Rename, Set public address, Edit labels) stay reachable from search.
    await user.keyboard("{Control>}k{/Control}");
    const bar = await screen.findByRole("dialog", { name: "Command bar" });
    expect(within(bar).getByRole("option", { name: "Rename hz-1" })).toBeVisible();
    expect(within(bar).getByRole("option", { name: "Set the public address of hz-1" })).toBeVisible();
    expect(within(bar).getByRole("option", { name: "Edit the labels of hz-1" })).toBeVisible();
    expect(within(bar).getByRole("option", { name: "Reboot hz-1" })).toBeVisible();
  });

  it("disables time zone change when the server is unreachable", async () => {
    const servers = feed<WatchServersResponse>();
    servers.push(changed(aServer({ ...hz2, connection: Connection.UNREACHABLE })), snapshotComplete);
    renderAt("/servers/srv_2/settings", { servers: { watchServers: servers.stream } });
    const settingsPanel = await screen.findByRole("region", { name: "Server settings" });
    expect(within(settingsPanel).getByRole("button", { name: "Change time zone" })).toBeDisabled();
  });
});
