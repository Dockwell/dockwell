// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  ControlMoveFollow,
  ControlMoveSchema,
  ControlMoveState,
  GetControlPlaneResponseSchema,
  PanelServedBy,
  Role,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { authState } from "../../test/auth";
import { type Api, feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const control = aServer({ id: "srv_1", name: "hz-1", controlServer: true, agentBuild: { version: "v0.5.0" } });

function renderMove(more: Api = {}) {
  const watch = feed<WatchServersResponse>();
  watch.push(changed(control), snapshotComplete);
  return renderAt("/settings/control-plane", {
    servers: { watchServers: watch.stream },
    settings: {
      getControlPlane: () =>
        create(GetControlPlaneResponseSchema, {
          controlPlane: {
            panel: { listen: "127.0.0.1:7600", servedBy: PanelServedBy.NONE, domain: "panel.example.com" },
          },
        }),
    },
    ...more,
  });
}

async function movePanel(): Promise<HTMLElement> {
  const region = await screen.findByRole("region", { name: "Move" });
  await waitFor(() => expect(region.querySelector("[aria-busy=true]")).toBeNull());
  return region;
}

describe("Moving the control server", () => {
  it("plans a move as the address is typed, and gives the command for the new machine once a passkey confirms it", async () => {
    const user = userEvent.setup();
    const planned: string[] = [];
    const { container } = renderMove({
      controlMove: {
        planControlMove: (req) => {
          planned.push(req.address);
          return {
            plan: {
              address: "https://203.0.113.9:7443",
              digest: "d1",
              steps: ["Run the command it gives on the new machine within 30 minutes"],
              servers: [{ id: "srv_1", name: "hz-1", follow: ControlMoveFollow.OLD_CONTROL_SERVER }],
              warnings: ["Point panel.example.com's DNS at the new machine"],
              panelDomain: "panel.example.com",
            },
          };
        },
        startControlMove: (req) => {
          expect(req.digest).toBe("d1");
          return {
            ticket: "dwm1.abc",
            installCommand: "curl -fsSL https://get.dockwell.dev | sudo sh -s -- --receive",
            receiveCommand: "sudo dockwell control receive",
            move: { id: "mov_1", state: ControlMoveState.READY },
          };
        },
      },
    });
    const region = await movePanel();
    await user.click(within(region).getByRole("button", { name: "Move control server" }));
    const sheet = await screen.findByRole("dialog", { name: "Move control server" });
    expect(within(sheet).getByRole("button", { name: "Start move" })).toBeDisabled();
    await user.type(within(sheet).getByLabelText("New machine's address"), "203.0.113.9");
    expect(
      await within(sheet).findByText("Run the command it gives on the new machine within 30 minutes."),
    ).toBeVisible();
    expect(within(sheet).getByText("Stays as a server, with everything on it")).toBeVisible();
    expect(within(sheet).getByRole("radiogroup", { name: "Panel at panel.example.com" })).toBeVisible();
    expect(planned.at(-1)).toBe("203.0.113.9");
    await expectAccessible(container);
    await user.click(within(sheet).getByRole("button", { name: "Start move" }));
    const done = await screen.findByRole("dialog", { name: "Run this on the new machine" });
    expect(within(done).getByText("sudo dockwell control receive")).toBeVisible();
    expect(within(done).getByText("curl -fsSL https://get.dockwell.dev | sudo sh -s -- --receive")).toBeVisible();
    expect(within(done).getByText("dwm1.abc")).toBeVisible();
  });

  it("says which servers are back on the control server a move brought the control plane to, and confirms it", async () => {
    const user = userEvent.setup();
    let confirmed = "";
    let state = ControlMoveState.MOVED;
    renderMove({
      controlMove: {
        getControlMove: () => ({
          move: create(ControlMoveSchema, {
            id: "mov_1",
            state,
            here: true,
            address: "https://203.0.113.9:7443",
            fromServer: "srv_old",
            fromServerName: "old-1",
            movedAt: timestampFromDate(new Date(2026, 10, 30)),
            wayBackUntil: timestampFromDate(new Date(2026, 11, 30)),
            servers: [
              { id: "srv_old", name: "old-1", arrived: true, follow: ControlMoveFollow.OLD_CONTROL_SERVER },
              {
                id: "srv_2",
                name: "edge-2",
                arrived: false,
                follow: ControlMoveFollow.COMMAND,
                repointCommand: "sudo dockwell agent repoint https://203.0.113.9:7443",
              },
            ],
          }),
        }),
        confirmControlMove: (req) => {
          confirmed = req.moveId;
          state = ControlMoveState.CONFIRMED;
          return { wayBackEnded: true };
        },
      },
    });
    const region = await movePanel();
    expect(within(region).getByText("The control plane moved here from old-1")).toBeVisible();
    const servers = within(region).getByRole("list", { name: "Servers since the move, 1 of 2 back" });
    expect(within(servers).getByText("Back")).toBeVisible();
    expect(within(servers).getByText("Not back yet")).toBeVisible();
    expect(within(servers).getByText("sudo dockwell agent repoint https://203.0.113.9:7443")).toBeVisible();
    await user.click(within(region).getByRole("button", { name: "Confirm move" }));
    await waitFor(() => expect(confirmed).toBe("mov_1"));
    expect(await within(region).findByText(/Moved here from old-1 on/)).toBeVisible();
  });

  it("offers no move to an admin, who isn't the owner", async () => {
    renderMove({ auth: { getAuthState: () => authState({ user: { role: Role.ADMIN } }) } });
    const region = await movePanel();
    expect(within(region).queryByRole("button", { name: "Move control server" })).toBeNull();
  });
});
