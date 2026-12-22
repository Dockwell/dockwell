// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import type { Flow } from "./flows.ts";
import { atWidth, onTop, pastTheEdge } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

export const flow: Flow = {
  order: 30.5,
  shard: 2,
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
    const fleet = JSON.parse(cli("servers", "list", "--json")) as {
      servers?: { id: string; name?: string; connection?: string }[];
    };
    const hasPending = fleet.servers?.some((s) => s.connection === "CONNECTION_PENDING") ?? false;
    let joinedStand = false;
    if ((fleet.servers?.length ?? 0) < 2 || !hasPending) {
      const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1];
      if (!ticket) throw new Error("the mesh stand-in needs a waiting server");
      execFileSync(bin, ["join", "--data-dir", join(data, "mesh-agent"), "--name", "mesh-stand", ticket], {
        encoding: "utf8",
        env: { ...shell, DOCKWELL_DATA_DIR: "" },
      });
      joinedStand = true;
    }
    const allServers = (
      JSON.parse(cli("servers", "list", "--json")) as {
        servers?: { id: string; name?: string; connection?: string }[];
      }
    ).servers;
    const primary = allServers?.[0];
    const joinedServer = joinedStand
      ? allServers?.find((s) => s.name === "mesh-stand" && s.connection === "CONNECTION_PENDING")
      : undefined;
    if (joinedStand && !joinedServer) {
      throw new Error("mesh-stand did not appear as a pending server after join");
    }
    const waitingServer = joinedServer ?? allServers?.find((s) => s.connection === "CONNECTION_PENDING");
    if (!primary) throw new Error("the mesh stand-in needs a primary server");
    if (!waitingServer) throw new Error("the mesh flow needs a server waiting for its agent");
    step("fleet mesh: Servers explains failed public tests and opens the Tailscale fix for review");
    const path = /\/dockwell\.v1\.ServerService\/GetServerMesh(\?|$)/;
    const planPath = /\/dockwell\.v1\.ChangeService\/PlanServerMesh(\?|$)/;
    await page.route(planPath, (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/proto",
        body: bytes(
          1,
          Buffer.concat([
            bytes(1, "chg_stand_mesh"),
            bytes(2, "Configure the fleet private network"),
            number(3, 1),
            bytes(
              7,
              Buffer.concat([
                bytes(2, number(1, 1)),
                bytes(
                  3,
                  Buffer.concat([bytes(2, Buffer.concat([bytes(1, "fleet.mesh"), bytes(3, "mesh")])), number(3, 2)]),
                ),
                number(11, 1),
              ]),
            ),
          ]),
        ),
      }),
    );
    const seconds = Math.floor(Date.now() / 1000);
    const peer = Buffer.concat([
      bytes(1, "srv_stand_secondary"),
      bytes(2, "stand-by"),
      bytes(3, number(1, 1_700_000_000)),
      number(4, 1024),
      number(5, 2048),
      bytes(6, "a mesh route is missing. Check for an overlapping route and reconnect the agent"),
      bytes(9, "relay"),
      bytes(570, "relay-stand"),
    ]);
    // A pair that fell back to Tailscale 14 minutes ago, whose public IPv4 failed its proof and is tried again
    // in 8 minutes, with the reviewed switch beside it. Both ends report it; the card lists it once.
    const fellBack = (id: string, name: string) =>
      Buffer.concat([
        bytes(1, id),
        bytes(2, name),
        bytes(3, number(1, seconds - 60)),
        number(8, 1),
        bytes(9, "tailscale"),
        bytes(13, "public_ipv4"),
        bytes(14, number(1, seconds - 14 * 60)),
        bytes(15, "active_path_failed"),
        bytes(16, "public_ipv4"),
        number(17, 1280),
        bytes(18, Buffer.concat([bytes(1, "srv_stand_primary"), bytes(2, "srv_stand_third"), bytes(3, "public_ipv4")])),
        bytes(20, bytes(1, "recovery_rejected")),
        bytes(21, number(1, seconds + 8 * 60)),
      ]);
    const server = Buffer.concat([
      bytes(1, "srv_stand_primary"),
      bytes(2, "stand-in server"),
      bytes(3, "10.111.255.1"),
      bytes(4, "10.112.0.0/20"),
      bytes(5, "192.0.2.10:51820"),
      bytes(6, "running"),
      bytes(8, peer),
      bytes(8, fellBack("srv_stand_third", "stand-third")),
    ]);
    const third = Buffer.concat([
      bytes(1, "srv_stand_third"),
      bytes(2, "stand-third"),
      bytes(3, "10.111.255.3"),
      bytes(4, "10.112.32.0/20"),
      bytes(5, "192.0.2.30:51820"),
      bytes(6, "running"),
      bytes(8, fellBack("srv_stand_primary", "stand-in server")),
    ]);
    const candidate = Buffer.concat([
      bytes(1, "srv_stand_primary"),
      bytes(2, "stand-in server"),
      bytes(10, "tailscale"),
      bytes(
        11,
        Buffer.concat([
          bytes(1, "stand-by"),
          bytes(2, "stand-in server"),
          bytes(3, "public_ipv4"),
          bytes(4, "192.0.2.10:51820"),
          bytes(5, "no_answer"),
        ]),
      ),
      bytes(
        11,
        Buffer.concat([
          bytes(1, "stand-by"),
          bytes(2, "stand-in server"),
          bytes(3, "tailscale"),
          bytes(4, "100.64.0.1:51820"),
          bytes(5, "passed"),
          number(6, 2400),
        ]),
      ),
    ]);
    const waiting = Buffer.concat([
      bytes(1, "srv_stand_secondary"),
      bytes(2, "stand-by"),
      bytes(6, "not_joined"),
      bytes(8, candidate),
      bytes(11, bytes(1, "use_tailscale")),
    ]);
    await page.route(path, (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/proto",
        body: Buffer.concat([bytes(3, server), bytes(3, waiting), bytes(3, third)]),
      }),
    );
    try {
      for (const width of [1440, 390]) {
        step(
          `fleet mesh: at ${width} px the fallback shows on the server, its pair and the counts, with one Switch to`,
        );
        await atWidth(page, { width, height: width === 390 ? 844 : 900 });
        await page.goto(`${origin}/servers`);
        const mesh = page.getByRole("region", { name: "Private network" });
        const counts = mesh.getByRole("list", { name: "Servers by private network state" });
        await counts.getByText("2 with pairs on a fallback", { exact: true }).waitFor({ timeout: 20_000 });
        // Dockwell tries the failed path again on its own, so it isn't a switch for a person to review.
        if ((await counts.locator(".mesh-count-review").count()) !== 0) {
          throw new Error("a switch Dockwell retries on its own counts as one to review");
        }
        // Folded on a phone, the card still shows each server with a pair on a fallback. Opening the fold would be
        // remembered for the flows after this one.
        await mesh
          .locator(".mesh-server summary", { hasText: "stand-in server" })
          .getByText("1 pair on a fallback", { exact: true })
          .waitFor();
        const pairs = mesh.getByRole("list", { name: "Each pair" });
        const fallback = pairs.getByRole("listitem").filter({
          has: page.getByRole("button", { name: "stand-in server and stand-third" }),
        });
        await fallback.getByText("On a fallback", { exact: true }).waitFor();
        await fallback.getByText(/Public IPv4 stopped answering 14 min ago/).waitFor();
        await fallback.getByText(/Public IPv4 failed its last proof\. Dockwell tries again in [78] min\./).waitFor();
        if ((await mesh.getByRole("button", { name: "Switch to Public IPv4" }).count()) !== 1) {
          throw new Error("the pair both ends report has more than one Switch to");
        }
        const edge = await pastTheEdge(page);
        if (edge.wider > 0) throw new Error(`Servers is ${edge.wider} px past the edge at ${width} px: ${edge.what}`);
      }
      await atWidth(page, { width: 1440, height: 900 });

      const mesh = page.getByRole("region", { name: "Private network" });
      const pair = mesh.getByRole("listitem").filter({
        has: page.getByRole("button", { name: "stand-in server and stand-by" }),
      });
      await pair.getByText("Needs attention", { exact: true }).waitFor();
      await pair.getByText("via relay-stand", { exact: true }).waitFor();
      await pair.getByText(/mesh route is missing/).waitFor();
      await pair.getByRole("button", { name: "stand-in server and stand-by" }).click();
      await pair.getByText(/received.*sent/).waitFor();
      await pair.getByText("Proposed path", { exact: true }).waitFor();
      await pair.getByText("No answer", { exact: true }).waitFor();
      await pair.getByText("Answered in 2.4 ms", { exact: true }).waitFor();
      await mesh.getByText("Not in the network yet", { exact: true }).waitFor();
      await mesh.getByRole("button", { name: "Review Tailscale plan" }).click();
      const plan = page.getByRole("dialog", { name: "Review plan" }).last();
      await plan.getByText("Applying this asks for your passkey").waitFor({ timeout: 20_000 });
      await plan.getByRole("button", { name: "Cancel", exact: true }).click();

      // E3: a server's own page shows its private network membership, facts, and peers.
      const ownServer = Buffer.concat([
        bytes(1, primary.id),
        bytes(2, primary.name ?? "primary"),
        bytes(3, "10.111.255.1"),
        bytes(4, "10.112.0.0/20"),
        bytes(5, "192.0.2.10:51820"),
        bytes(6, "running"),
        bytes(8, fellBack("srv_stand_third", "stand-third")),
      ]);
      const ownThird = Buffer.concat([
        bytes(1, "srv_stand_third"),
        bytes(2, "stand-third"),
        bytes(3, "10.111.255.3"),
        bytes(4, "10.112.32.0/20"),
        bytes(5, "192.0.2.30:51820"),
        bytes(6, "running"),
        bytes(8, fellBack(primary.id, primary.name ?? "primary")),
      ]);
      await page.unroute(path);
      await page.route(path, (route) =>
        route.fulfill({
          status: 200,
          contentType: "application/proto",
          body: Buffer.concat([bytes(3, ownServer), bytes(3, ownThird)]),
        }),
      );
      for (const width of [1440, 1024, 390]) {
        step(`fleet mesh: at ${width} px a server's page shows its private network facts and fallback peer (E3)`);
        await atWidth(page, { width, height: width === 390 ? 844 : 900 });
        await page.goto(`${origin}/servers/${primary.id}`);
        const card = page.getByRole("region", { name: "Private network" });
        await card.getByText("10.111.255.1", { exact: true }).waitFor({ timeout: 20_000 });
        await card.getByText("10.112.0.0/20", { exact: true }).waitFor();
        await card.getByText("1 pair on a fallback", { exact: true }).waitFor();
        const peerRow = card.getByRole("listitem").filter({
          has: page.getByRole("button", { name: "stand-third", exact: true }),
        });
        await peerRow.getByText("On a fallback", { exact: true }).waitFor();
        await peerRow.getByRole("button", { name: "Switch to Public IPv4" }).waitFor();
        const edge = await pastTheEdge(page);
        if (edge.wider > 0) {
          throw new Error(`Server page private network is ${edge.wider} px past the edge at ${width} px: ${edge.what}`);
        }
      }
      step(
        "fleet mesh: a waiting server's Private network says nothing reported yet and leaves its start action to the top callout (F8, L1)",
      );
      const waitingMesh = Buffer.concat([
        bytes(1, waitingServer.id),
        bytes(2, waitingServer.name ?? "mesh-stand"),
        bytes(6, "not_joined"),
      ]);
      await page.unroute(path);
      await page.route(path, (route) =>
        route.fulfill({
          status: 200,
          contentType: "application/proto",
          body: Buffer.concat([bytes(3, ownServer), bytes(3, waitingMesh)]),
        }),
      );
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/servers/${waitingServer.id}`);
      const card = page.getByRole("region", { name: "Private network" });
      await card.getByText("Waiting for its agent", { exact: true }).waitFor({ timeout: 20_000 });
      await card.getByText("Nothing reported yet. It joins once its agent connects.", { exact: true }).waitFor();
      await page.getByRole("button", { name: "Copy the start command" }).waitFor();
      if ((await card.getByRole("button", { name: "Copy the start command" }).count()) !== 0) {
        throw new Error("a waiting server's Private network repeats 'Copy the start command' from the top callout");
      }
      if ((await card.getByText("As last reported.").count()) !== 0) {
        throw new Error("a waiting server's Private network still claims 'As last reported.'");
      }
      if ((await card.getByRole("button", { name: "Review network plan" }).count()) !== 0) {
        throw new Error("a waiting server's Private network still offers 'Review network plan'");
      }
      if ((await card.getByRole("button", { name: "Set up private network" }).count()) !== 0) {
        throw new Error("a waiting server's Private network still offers 'Set up private network'");
      }
      if (joinedServer) {
        await page.goto(`${origin}/servers/${joinedServer.id}`);
        await page.getByRole("button", { name: "Actions for mesh-stand" }).click();
        await page.getByRole("menuitem", { name: "Remove from fleet" }).click();
        const plan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        const leave = plan.getByRole("button", { name: "Remove mesh-stand" });
        await leave.waitFor({ timeout: 20_000 });
        await leave.click();
        const done = page.getByRole("dialog").last().getByRole("button", { name: "Done", exact: true });
        await done.waitFor({ timeout: 60_000 });
        await done.click();
        await page.waitForURL(/\/servers(\?|$)/, { timeout: 20_000 });
        const after = JSON.parse(cli("servers", "list", "--json")) as { servers?: { id: string }[] };
        if (after.servers?.some((s) => s.id === joinedServer.id)) {
          throw new Error(`mesh-stand (${joinedServer.id}) is still listed after removal`);
        }
      }
      await atWidth(page, { width: 1440, height: 900 });
    } finally {
      await page.unroute(path);
      await page.unroute(planPath);
    }
  },
};
