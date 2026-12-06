// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  ChangeSchema,
  ChangeState,
  PackageManager,
  type PlanHostToolboxRequest,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { watched } from "../../test/changes";
import { feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const hz2 = aServer({ id: "srv_2", name: "hz-2" });

describe("Toolbox time zone editor (#1073 N2, N3)", () => {
  it("disables Review plan until the zone changes, sends the timeZone operation, and invalidates cached updates", async () => {
    const user = userEvent.setup();
    const servers = feed<WatchServersResponse>();
    servers.push(changed(hz2), snapshotComplete);

    let liveZone = "Europe/Amsterdam";
    const getHostToolbox = vi.fn(() => ({
      status: {
        hostname: "hz-2",
        timeZone: liveZone,
        timeZones: ["UTC", "Europe/Amsterdam", "Asia/Shanghai"],
        dnsOwner: "systemd-resolved",
      },
    }));
    const getServerUpdates = vi.fn(() => ({
      updates: {
        serverId: "srv_2",
        manager: PackageManager.APT,
        readTime: timestampFromDate(new Date("2026-12-06T12:00:00Z")),
        automatic: {
          tool: "unattended-upgrades",
          on: true,
          updateTime: "04:00",
          serverTimeZone: liveZone,
          serverUtcOffsetSeconds: liveZone === "Asia/Shanghai" ? 28800 : 3600,
        },
      },
    }));
    const watchChange = feed<WatchChangeResponse>();
    const planHostToolbox = vi.fn((_req: PlanHostToolboxRequest) => ({
      change: {
        id: "chg_tz_tb",
        summary: "Change time zone on hz-2",
        state: ChangeState.PLANNED,
      },
    }));
    const applyChange = vi.fn(() => {
      liveZone = "Asia/Shanghai";
      const applied = create(ChangeSchema, {
        id: "chg_tz_tb",
        summary: "Change time zone on hz-2",
        state: ChangeState.APPLIED,
      });
      watchChange.push(watched(applied));
      return { change: applied };
    });

    // Visit Updates first so GetServerUpdates is warm in React Query's cache with Europe/Amsterdam.
    renderAt("/servers/srv_2/updates", {
      servers: { watchServers: servers.stream, getHostToolbox },
      updates: { getServerUpdates },
      changes: {
        planHostToolbox,
        applyChange,
        watchChange: watchChange.stream,
        getChange: () => ({
          change: { id: "chg_tz_tb", summary: "Change time zone on hz-2", state: ChangeState.APPLIED },
        }),
      },
    });

    await screen.findByText(/Europe\/Amsterdam/);
    const updateReadsBefore = getServerUpdates.mock.calls.length;

    // Switch to Toolbox and open the shared Time zone sheet.
    await user.click(screen.getByRole("link", { name: "Toolbox" }));
    const identityPanel = await screen.findByRole("region", { name: "Identity and time" });
    await within(identityPanel).findByText("Europe/Amsterdam");

    await user.click(within(identityPanel).getByRole("button", { name: "Change time zone" }));
    const tzDialog = await screen.findByRole("dialog", { name: "Time zone" });
    expect(tzDialog).toHaveTextContent("hz-2");
    expect(tzDialog).toHaveTextContent("Times on this server, its logs and its schedules use it.");

    const select = within(tzDialog).getByRole("combobox", { name: "Time zone" });
    expect(select).toHaveValue("Europe/Amsterdam");
    const reviewBtn = within(tzDialog).getByRole("button", { name: "Review plan" });
    expect(reviewBtn).toBeDisabled();

    await user.selectOptions(select, "Asia/Shanghai");
    expect(reviewBtn).toBeEnabled();
    await user.click(reviewBtn);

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

    const planDialog = await screen.findByRole("dialog", { name: "Review plan" });
    await user.click(within(planDialog).getByRole("button", { name: /^Apply plan/ }));
    await user.click(await screen.findByRole("button", { name: "Done" }));

    await within(identityPanel).findByText("Asia/Shanghai");

    // Returning to Updates immediately shows Asia/Shanghai because Toolbox invalidated GetServerUpdates.
    await user.click(screen.getByRole("link", { name: "Updates" }));
    await screen.findByText(/Asia\/Shanghai/);
    expect(getServerUpdates.mock.calls.length).toBeGreaterThan(updateReadsBefore);
  });
});
