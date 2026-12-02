// SPDX-License-Identifier: AGPL-3.0-only

import { type ChildProcess, execFileSync, spawn } from "node:child_process";
import { mkdirSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { startGitServer } from "./build-flow.ts";
import type { Flow } from "./flows.ts";
import { atWidth, onTop } from "./sheets.ts";

const servers = ["build-web-1", "build-web-2", "build-web-3"];
const name = "git-fleet-web";

interface BuildRead {
  serviceId: string;
  changeId: string;
  serverName: string;
  transfers: { serverName: string; digest: string; state: string }[];
}

export const flow: Flow = {
  order: 1300,
  async run(page, { origin, bin, data, env, step, shoot }) {
    const root = dirname(resolve(bin));
    const common = {
      ...process.env,
      ...env,
      USER: "mira",
      DOCKWELL_URL: "",
      DOCKWELL_TOKEN: "",
      DOCKWELL_TEST_MESH: "1",
    };
    const cli = (...args: string[]) =>
      execFileSync(bin, [...args, "--data-dir", data, "--log-format", "json"], {
        encoding: "utf8",
        env: { ...common, XDG_CONFIG_HOME: join(data, "cli-config") },
      });
    const ids = new Map<string, string>();
    const children: ChildProcess[] = [];
    const git = await startGitServer(join(root, "gitserve"), join(data, "fleet-builders-git"));
    let deployed = false;
    try {
      cli("login", "--local");
      step("fleet builders: three replica servers join the private network");
      for (const server of servers) {
        const dir = join(data, server);
        mkdirSync(dir, { recursive: true });
        const engine = spawn(join(root, "fakedocker"), [dir], { stdio: ["ignore", "pipe", "inherit"] });
        children.push(engine);
        const socket = await new Promise<string>((done, fail) => {
          const timer = setTimeout(() => fail(new Error("the fake Docker Engine did not start")), 15_000);
          engine.stdout?.once("data", (raw: Buffer) => {
            clearTimeout(timer);
            done(raw.toString().trim());
          });
          engine.once("exit", (status) => {
            clearTimeout(timer);
            fail(new Error(`the fake Docker Engine exited with ${status}`));
          });
        });
        const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1];
        if (!ticket) throw new Error("the control plane did not create an enrollment ticket");
        const agent = join(dir, "agent");
        execFileSync(bin, ["join", "--data-dir", agent, "--name", server, ticket], {
          env: { ...common, DOCKWELL_DATA_DIR: "" },
        });
        children.push(
          spawn(bin, ["run", "--data-dir", agent, "--log-format", "json"], {
            stdio: "ignore",
            env: { ...common, DOCKWELL_DATA_DIR: "", DOCKER_HOST: `unix://${socket}` },
          }),
        );
      }
      for (let i = 0; i < 100 && ids.size < servers.length; i++) {
        const fleet = JSON.parse(cli("servers", "list", "--json")) as {
          servers?: { name: string; id: string; connection: string }[];
        };
        for (const s of fleet.servers ?? []) {
          if (servers.includes(s.name) && s.connection === "CONNECTION_CONNECTED") ids.set(s.name, s.id);
        }
        if (ids.size < servers.length) await page.waitForTimeout(300);
      }
      if (ids.size !== servers.length) throw new Error(`only ${[...ids.keys()].join(", ")} connected`);
      for (const [server, id] of ids) {
        cli(
          "servers",
          "label",
          "--server-ids",
          id,
          "--set",
          "pool:git-web",
          ...(server === "build-web-2" ? ["--set", "role:builder"] : []),
          "--yes",
        );
      }

      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/servers`);
      const network = page.getByRole("region", { name: "Private network" });
      const applyMeshPlan = async () => {
        const plan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        await plan.getByRole("button", { name: /^Apply plan/ }).click();
        const done = page.getByRole("dialog").last().getByRole("button", { name: "Done", exact: true });
        const confirm = page.getByRole("button", { name: "Confirm with your passkey" });
        await Promise.race([
          done.waitFor({ timeout: 60_000 }),
          confirm.waitFor({ timeout: 60_000 }).then(() => confirm.click()),
        ]);
        await done.click({ timeout: 60_000 });
      };
      // Before the network reports, a row says the network's own fact, never the fleet's words for a server whose
      // agent hasn't connected, as every agent here has.
      const builderName = page.locator("summary").getByText("build-web-2", { exact: true });
      const builder = network.locator(".mesh-server-row").filter({ has: builderName });
      const said = (await builder.locator("summary .dw-status-label").first().textContent({ timeout: 30_000 })) ?? "";
      if (!/^(No network report yet|Waiting for (?!its agent).+|Not in the network yet|Checking paths)$/.test(said)) {
        throw new Error(`before the network reports, build-web-2's row says "${said}"`);
      }
      if ((await network.getByText("Waiting for its agent").count()) > 0) {
        throw new Error("the private network card says a connected server waits for its agent");
      }
      // Four servers fit a wide screen's card, a row each, with Configure for the options.
      await network.getByRole("button", { name: /^(Configure|Options)$/ }).click({ timeout: 30_000 });
      const settings = page.getByRole("dialog", { name: "Private network options" });
      await settings.getByText("Advanced", { exact: true }).click();
      await settings.getByLabel("Server to override").selectOption({ label: "build-web-2" });
      await settings.getByLabel("Endpoint override").fill("192.0.2.10:51820");
      await settings.getByRole("button", { name: "Review plan" }).click();
      await applyMeshPlan();

      // Membership and consent for the override go through the same review.
      await builder.locator("summary").getByText("Running", { exact: true }).waitFor({ timeout: 30_000 });

      step("fleet builders: a Git deployment builds once and starts three replicas with the same image");
      cli(
        "services",
        "create",
        name,
        "--project",
        "default",
        "--build-git-url",
        `${git.url}/web.git`,
        "--build-git-ref",
        "main",
        "--build-builder",
        "dockerfile",
        "--app-command",
        "serve",
        "--placement-replicas",
        "3",
        "--placement-selector",
        "pool:git-web",
        "--yes",
      );
      deployed = true;
      let builds: BuildRead[] = [];
      for (let i = 0; i < 100; i++) {
        builds =
          (JSON.parse(cli("builds", "list", name, "--project", "default", "--json")) as { builds?: BuildRead[] })
            .builds ?? [];
        if (builds.length === 1 && builds[0]?.transfers.filter((r) => r.state === "ready").length === 2) break;
        await page.waitForTimeout(300);
      }
      const built = builds[0];
      if (
        builds.length !== 1 ||
        built?.serverName !== "build-web-2" ||
        built.transfers.length !== 2 ||
        built.transfers.some((r) => r.state !== "ready" || !r.digest.startsWith("sha256:")) ||
        new Set(built.transfers.map((r) => r.digest)).size !== 1
      ) {
        throw new Error(`expected one labelled builder and two verified transfers, got ${JSON.stringify(builds)}`);
      }
      let rollout: { state?: string; error?: string } | undefined;
      for (let i = 0; i < 100; i++) {
        rollout = (JSON.parse(cli("changes", "get", built.changeId, "--json")) as { change?: typeof rollout }).change;
        if (rollout?.state !== "CHANGE_STATE_APPLYING") break;
        await page.waitForTimeout(300);
      }
      if (rollout?.state !== "CHANGE_STATE_APPLIED") {
        throw new Error(`the fleet rollout did not apply: ${JSON.stringify(rollout)}`);
      }
      for (const width of [1440, 390]) {
        await atWidth(page, { width, height: 900 });
        await page.goto(`${origin}/apps/${built.serviceId}`);
        await page.getByRole("heading", { level: 1, name, exact: true }).waitFor({ timeout: 30_000 });
        const source = page.getByRole("region", { name: "Source", exact: true });
        await source.getByText("Build server", { exact: true }).waitFor({ timeout: 30_000 });
        await source.getByText("build-web-2", { exact: true }).waitFor();
        await source.getByText("Ready", { exact: true }).nth(1).waitFor();
        const placement = JSON.parse(cli("services", "placement", name, "--project", "default", "--json")) as {
          servers?: { replica?: boolean; serverName: string }[];
        };
        const replicas = placement.servers
          ?.filter((s) => s.replica)
          .map((s) => s.serverName)
          .sort();
        if (JSON.stringify(replicas) !== JSON.stringify(servers)) {
          throw new Error(`expected three replicas at ${width} px, got ${JSON.stringify(replicas)}`);
        }
        const fits = await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1);
        if (!fits) throw new Error(`Source overflows at ${width} px`);
        await shoot(page, `fleet-builders-${width}`);
      }
    } finally {
      await atWidth(page, { width: 1440, height: 900 });
      if (deployed) {
        try {
          cli("services", "delete", name, "--project", "default", "--yes");
        } catch {
          console.error("fleet builders: the temporary app could not be removed");
        }
      }
      for (const [server, id] of ids) {
        try {
          await page.goto(`${origin}/servers/${id}`);
          await page.getByRole("button", { name: `Actions for ${server}` }).click({ timeout: 10_000 });
          await page.getByRole("menuitem", { name: "Remove from fleet" }).click();
          const choosing = page.getByRole("dialog", { name: "Remove server" });
          const review = choosing.getByRole("button", { name: "Plan removal" });
          if (await review.isVisible({ timeout: 2000 }).catch(() => false)) await review.click();
          const removal = onTop(page.getByRole("dialog", { name: "Review plan" }));
          await removal.getByRole("button", { name: `Remove ${server}` }).click({ timeout: 10_000 });
          await page
            .getByRole("dialog")
            .last()
            .getByRole("button", { name: "Done", exact: true })
            .click({ timeout: 20_000 });
        } catch {
          console.error(`fleet builders: ${server} could not be removed through its plan`);
        }
      }
      for (const child of children.reverse()) child.kill("SIGTERM");
      git.stop();
    }
  },
};
