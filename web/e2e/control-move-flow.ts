// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync } from "node:child_process";

import type { Flow } from "./flows.ts";
import { atWidth } from "./sheets.ts";

// Moving the control server (ADR 0126), as far as one stand goes: the owner plans a
// move in the panel as they type the new machine's address, confirms it with their
// passkey, and gets the one-time command for the new machine; the panel then waits
// for it, and cancelling voids the ticket. The handover itself takes two machines,
// which scripts/control-move.sh runs.
export const flow: Flow = {
  order: 1215,
  shard: 2,
  async run(page, { origin, bin, data, env, shoot, step }) {
    step("control move: the owner plans a move to a new machine as they type its address");
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/settings/control-plane`);
    const panel = page.getByRole("region", { name: "Move", exact: true });
    await panel.getByRole("button", { name: "Move control server" }).click();
    const sheet = page.getByRole("dialog", { name: "Move control server" });
    await sheet.getByLabel("New machine's address").fill("203.0.113.50");
    await sheet.getByText("Run the command it gives on the new machine within 30 minutes", { exact: false }).waitFor();
    await sheet.getByText("Stays as a server, with everything on it").waitFor();
    await shoot(page, "control-move-plan");

    step("control move: a passkey bound to the plan starts it, and the panel gives the command for the new machine");
    await sheet.getByRole("button", { name: "Start move" }).click();
    const done = page.getByRole("dialog", { name: "Run this on the new machine" });
    await done.getByText("sudo dockwell control receive", { exact: true }).waitFor();
    await done.getByText(/sudo sh -s -- --receive$/).waitFor();
    await done.getByText(/^dwm1\./).waitFor();
    await shoot(page, "control-move-ticket");
    await done.getByRole("button", { name: "Done" }).click();
    await done.waitFor({ state: "hidden" });
    await panel.getByText(/^The ticket for https:\/\/203\.0\.113\.50:7443 works once/).waitFor();

    const status = () =>
      execFileSync(bin, ["control", "move", "status", "--data-dir", data], {
        encoding: "utf8",
        env: { ...process.env, ...env },
      });
    if (!status().includes("A move to https://203.0.113.50:7443 waits for the new machine")) {
      throw new Error(`dockwell control move status doesn't say the move waits: ${status()}`);
    }

    step("control move: cancelling voids the ticket, and the panel offers a move again");
    await panel.getByRole("button", { name: "Cancel move" }).click();
    await panel.getByRole("button", { name: "Move control server" }).waitFor();
    await panel.getByText(/The last move, to https:\/\/203\.0\.113\.50:7443, didn't happen/).waitFor();
    if (!status().includes("was cancelled")) {
      throw new Error(`dockwell control move status doesn't say the move was cancelled: ${status()}`);
    }
  },
};
