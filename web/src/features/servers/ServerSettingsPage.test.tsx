// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import {
  ChangeSchema,
  ChangeState,
  Connection,
  type PlanHostToolboxRequest,
  PublicAddressSource,
  type RenameServerRequest,
  Role,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { PHONE_QUERY } from "@dockwell/ui";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { authState, mira } from "../../test/auth";
import { watched } from "../../test/changes";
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

    // 4. Time zone lazily loads timeZones from GetHostToolbox, shows the shared hint and submits PlanHostToolbox.
    expect(getHostToolbox).not.toHaveBeenCalled();
    await user.click(within(settingsPanel).getByRole("button", { name: "Change time zone" }));
    const tzDialog = await screen.findByRole("dialog", { name: "Time zone" });
    const select = await within(tzDialog).findByRole("combobox", { name: "Time zone" });
    expect(tzDialog).toHaveTextContent("Times on this server, its logs and its schedules use it.");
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

  it("disables time zone change when the server is unreachable and marks the zone as last known (#1073 L5)", async () => {
    const servers = feed<WatchServersResponse>();
    servers.push(changed(aServer({ ...hz2, connection: Connection.UNREACHABLE })), snapshotComplete);
    renderAt("/servers/srv_2/settings", {
      servers: { watchServers: servers.stream },
      updates: {
        getServerUpdates: () => ({
          updates: { automatic: { serverTimeZone: "Europe/Amsterdam", serverUtcOffsetSeconds: 3600 } },
        }),
      },
    });
    const settingsPanel = await screen.findByRole("region", { name: "Server settings" });
    await within(settingsPanel).findByText("Europe/Amsterdam");
    expect(settingsPanel).toHaveTextContent("Last known · hz-2 is down");
    expect(settingsPanel).not.toHaveTextContent("on this server");
    expect(within(settingsPanel).getByRole("button", { name: "Change time zone" })).toBeDisabled();
  });

  it("explains when the time zone can't be read on a connected server while keeping Change available (#1073 L5)", async () => {
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz2), snapshotComplete);
    renderAt("/servers/srv_2/settings", {
      servers: {
        watchServers: servers.stream,
        getHostToolbox: () => ({ status: { timeZone: "", timeZones: [] } }),
      },
      updates: { getServerUpdates: () => ({ updates: {} }) },
    });
    const settingsPanel = await screen.findByRole("region", { name: "Server settings" });
    await within(settingsPanel).findByText("Unknown");
    expect(settingsPanel).toHaveTextContent("Dockwell can't read it now");
    expect(within(settingsPanel).getByRole("button", { name: "Change time zone" })).toBeEnabled();
  });

  it.each([
    ["developer", Role.DEVELOPER],
    ["viewer", Role.VIEWER],
  ])("leaves out the Time zone row with no skeleton for a %s (#1073 H1)", async (_label, role) => {
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz2), snapshotComplete);
    const getHostToolbox = vi.fn();
    const getServerUpdates = vi.fn();
    const { container } = renderAt("/servers/srv_2/settings", {
      auth: { getAuthState: () => authState({ user: { ...mira, role } }) },
      servers: { watchServers: servers.stream, getHostToolbox },
      updates: { getServerUpdates },
    });

    const settingsPanel = await screen.findByRole("region", { name: "Server settings" });
    const terms = Array.from(settingsPanel.querySelectorAll("dt")).map((el) => el.textContent);
    expect(terms).toEqual(["Name", "Public address", "Labels"]);
    expect(settingsPanel.querySelector(".dw-skeleton")).toBeNull();
    expect(getHostToolbox).not.toHaveBeenCalled();
    expect(getServerUpdates).not.toHaveBeenCalled();
    await expectAccessible(container);
  });

  it("shows the new time zone immediately after a change even while updates holds the old snapshot, and lets you change back (#1073 H2)", async () => {
    const user = userEvent.setup();
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz2), snapshotComplete);
    let liveTimeZone = "Europe/Amsterdam";
    const getHostToolbox = vi.fn(() => ({
      status: { timeZone: liveTimeZone, timeZones: ["UTC", "Europe/Amsterdam", "Asia/Shanghai"] },
    }));
    const watchChange = feed<WatchChangeResponse>();
    const planHostToolbox = vi.fn(() => ({
      change: {
        id: "chg_tz_1",
        summary: "Change time zone on hz-2",
        state: ChangeState.PLANNED,
      },
    }));
    const applyChange = vi.fn(() => {
      liveTimeZone = "Asia/Shanghai";
      const applied = create(ChangeSchema, {
        id: "chg_tz_1",
        summary: "Change time zone on hz-2",
        state: ChangeState.APPLIED,
      });
      watchChange.push(watched(applied));
      return { change: applied };
    });

    const getServerUpdates = vi.fn(() => ({
      updates: { automatic: { serverTimeZone: "Europe/Amsterdam", serverUtcOffsetSeconds: 3600 } },
    }));

    renderAt("/servers/srv_2/settings", {
      servers: { watchServers: servers.stream, getHostToolbox },
      // Updates snapshot stays stale here to also prove live toolbox wins over an outdated updates read.
      updates: { getServerUpdates },
      changes: {
        planHostToolbox,
        applyChange,
        watchChange: watchChange.stream,
        getChange: () => ({
          change: { id: "chg_tz_1", summary: "Change time zone on hz-2", state: ChangeState.APPLIED },
        }),
      },
    });

    const settingsPanel = await screen.findByRole("region", { name: "Server settings" });
    await within(settingsPanel).findByText("Europe/Amsterdam");
    const readsBefore = getServerUpdates.mock.calls.length;

    await user.click(within(settingsPanel).getByRole("button", { name: "Change time zone" }));
    const tzDialog = await screen.findByRole("dialog", { name: "Time zone" });
    await user.selectOptions(await within(tzDialog).findByRole("combobox", { name: "Time zone" }), "Asia/Shanghai");
    await user.click(within(tzDialog).getByRole("button", { name: "Review plan" }));

    const planDialog = await screen.findByRole("dialog", { name: "Review plan" });
    await user.click(within(planDialog).getByRole("button", { name: /^Apply plan/ }));
    const doneBtn = await screen.findByRole("button", { name: "Done" });
    await user.click(doneBtn);

    // The row must immediately switch to Asia/Shanghai even though GetServerUpdates still returns Europe/Amsterdam,
    // and GetServerUpdates is invalidated so the Updates tab refetches the fresh zone (#1073 N2).
    await within(settingsPanel).findByText("Asia/Shanghai");
    expect(settingsPanel).not.toHaveTextContent("Europe/Amsterdam");
    await waitFor(() => expect(getServerUpdates.mock.calls.length).toBeGreaterThan(readsBefore));

    // Reopening the sheet uses Asia/Shanghai as currentZone, so switching back to Europe/Amsterdam is enabled.
    await user.click(within(settingsPanel).getByRole("button", { name: "Change time zone" }));
    const reopened = await screen.findByRole("dialog", { name: "Time zone" });
    const reopenedSelect = await within(reopened).findByRole("combobox", { name: "Time zone" });
    expect(reopenedSelect).toHaveValue("Asia/Shanghai");
    await user.selectOptions(reopenedSelect, "Europe/Amsterdam");
    expect(within(reopened).getByRole("button", { name: "Review plan" })).toBeEnabled();
  });
});
