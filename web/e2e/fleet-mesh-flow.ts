// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import type { Flow } from "./flows.ts";
import { bytes, number } from "./wire.ts";

export const flow: Flow = {
  order: 30.5,
  async run(page, { origin, step, bin, data, env }) {
    const shell = {
      ...process.env,
      ...env,
      USER: "mira",
      DOCKWELL_URL: "",
      DOCKWELL_TOKEN: "",
      XDG_CONFIG_HOME: join(data, "cli-config"),
    };
    const cli = (...args: string[]) =>
      execFileSync(bin, [...args, "--data-dir", data, "--log-format", "json"], { encoding: "utf8", env: shell });
    cli("login", "--local");
    const fleet = JSON.parse(cli("servers", "list", "--json")) as { servers?: { id: string }[] };
    if ((fleet.servers?.length ?? 0) < 2) {
      const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1];
      if (!ticket) throw new Error("the mesh stand-in needs a second server");
      execFileSync(bin, ["join", "--data-dir", join(data, "mesh-agent"), "--name", "mesh-stand", ticket], {
        encoding: "utf8",
        env: { ...shell, DOCKWELL_DATA_DIR: "" },
      });
    }
    step("fleet mesh: Servers shows peer handshakes, transfer and a route failure on a mesh stand-in");
    const path = /\/dockwell\.v1\.ServerService\/GetServerMesh(\?|$)/;
    const peer = Buffer.concat([
      bytes(1, "srv_stand_secondary"),
      bytes(2, "stand-by"),
      bytes(3, number(1, 1_700_000_000)),
      number(4, 1024),
      number(5, 2048),
      bytes(6, "a mesh route is missing. Check for an overlapping route and reconnect the agent"),
      bytes(570, "relay-stand"),
    ]);
    const server = Buffer.concat([
      bytes(1, "srv_stand_primary"),
      bytes(2, "stand-in server"),
      bytes(3, "10.111.255.1"),
      bytes(4, "10.112.0.0/20"),
      bytes(5, "192.0.2.10:51820"),
      bytes(6, "running"),
      bytes(8, peer),
    ]);
    await page.route(path, (route) =>
      route.fulfill({ status: 200, contentType: "application/proto", body: bytes(3, server) }),
    );
    try {
      await page.goto(`${origin}/servers`);
      const mesh = page.getByRole("region", { name: "Private network" });
      await mesh.getByText("stand-in server", { exact: true }).click({ timeout: 20_000 });
      await mesh.getByText("Running", { exact: true }).waitFor();
      await mesh.getByText("stand-by", { exact: true }).waitFor();
      await mesh.getByText("via relay-stand", { exact: true }).waitFor();
      await mesh.getByText(/received.*sent/).waitFor();
      await mesh.getByText(/mesh route is missing/).waitFor();
      await mesh.getByRole("button", { name: "Configure mesh" }).click();
      await page.getByRole("dialog", { name: "Configure mesh" }).getByRole("button", { name: "Review plan" }).click();
      const plan = page.getByRole("dialog", { name: "Review plan" }).last();
      await plan.getByText("Applying this asks for your passkey").waitFor({ timeout: 20_000 });
      await plan.getByRole("button", { name: "Cancel", exact: true }).click();
    } finally {
      await page.unroute(path);
    }
  },
};
