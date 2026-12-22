// SPDX-License-Identifier: AGPL-3.0-only

import { type ChildProcess, execFile, execFileSync, spawn, spawnSync } from "node:child_process";
import { existsSync, mkdirSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { promisify } from "node:util";
import { dockerAct, dockerProbe } from "./docker-probe.ts";
import type { Flow } from "./flows.ts";
import { startFakeCaddyAdmin } from "./previews-flow.ts";
import { atWidth } from "./sheets.ts";

const servers = ["engine-1", "engine-2", "engine-3"];
const name = "upgrade-demo";

// The same absolute tool paths as the agent uses on a Debian host, all rooted
// under this server's private stand. Only a real install changes /version.
function packages(dir: string) {
  mkdirSync(join(dir, "usr/bin"), { recursive: true });
  mkdirSync(join(dir, "etc"), { recursive: true });
  mkdirSync(join(dir, "run/systemd/system"), { recursive: true });
  writeFileSync(join(dir, "etc/os-release"), "ID=debian\nVERSION_CODENAME=bookworm\n");
  function tool(cmd: string, script: string) {
    writeFileSync(join(dir, "usr/bin", cmd), `#!/bin/sh\nset -eu\n${script}\n`, { mode: 0o755 });
  }
  tool("dpkg-query", "echo 'docker-ce: /usr/bin/dockerd'");
  tool("dpkg", 'test "$1" = --compare-versions');
  tool(
    "apt-cache",
    `case "$1" in
 policy)
  for p in docker-ce docker-ce-cli; do
   printf '%s:\\n  Installed: 5:27.3.1-1\\n  Candidate: 5:27.5.1-1\\n' "$p"
  done
  printf 'containerd.io:\\n  Installed: 1.7.22-1\\n  Candidate: 1.7.22-1\\n';;
 madison)
  for p in docker-ce docker-ce-cli; do
   for v in 27.5.1 27.3.1; do echo "$p | 5:$v-1 | https://download.docker.com/linux/debian bookworm/stable amd64 Packages"; done
  done
  echo "containerd.io | 1.7.22-1 | https://download.docker.com/linux/debian bookworm/stable amd64 Packages";;
esac`,
  );
  tool(
    "apt-get",
    `if test "$1" = --simulate; then
  for p in docker-ce docker-ce-cli; do echo "Inst $p [5:27.3.1-1] (5:27.5.1-1 Docker:bookworm [amd64])"; done
else
  sleep 1
  echo 27.5.1 > "${dir}/version"
fi`,
  );
  tool("systemd-run", 'while [ "$1" != -- ]; do shift; done; shift; exec "$@"');
  tool("systemctl", "echo inactive");
}

export const flow: Flow = {
  order: 9900,
  shard: 2,
  async run(page, { origin, bin, data, env, step }) {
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
    const sockets = new Map<string, string>();

    let stopCaddy: (() => Promise<void>) | undefined;
    try {
      cli("login", "--local");
      step("Docker upgrade: three Debian servers join");
      for (const server of servers) {
        const dir = join(data, server);
        mkdirSync(dir, { recursive: true });
        packages(dir);
        const engine = spawn(join(root, "fakedocker"), [dir], {
          stdio: ["ignore", "pipe", "inherit"],
          env: { ...process.env, FAKEDOCKER_VERSION_FILE: join(dir, "version") },
        });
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
        sockets.set(server, socket);
        const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1];
        if (!ticket) throw new Error("the control plane did not create an enrollment ticket");
        const agent = join(dir, "agent");
        execFileSync(bin, ["join", "--data-dir", agent, "--name", server, ticket], {
          env: { ...common, DOCKWELL_DATA_DIR: "" },
        });
        children.push(
          spawn(bin, ["run", "--data-dir", agent, "--log-format", "json"], {
            stdio: "ignore",
            env: { ...common, DOCKWELL_DATA_DIR: "", DOCKWELL_TEST_PACKAGES: dir, DOCKER_HOST: `unix://${socket}` },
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
      for (const server of ["engine-1", "engine-2"]) {
        cli("servers", "label", "--server-ids", ids.get(server) ?? "", "--set", "pool:upgrades", "--yes");
      }
      cli(
        "services",
        "create",
        name,
        "--project",
        "default",
        "--app-image",
        "nginx:1.28",
        "--placement-replicas",
        "2",
        "--placement-selector",
        "pool:upgrades",
        "--yes",
      );
      const last = ids.get("engine-3") ?? "";
      // Add the third member after placement to keep the two replicas deterministic.
      cli("servers", "label", "--server-ids", last, "--set", "pool:upgrades", "--yes");
      cli(
        "services",
        "create",
        "upgrade-local",
        "--project",
        "default",
        "--on",
        last,
        "--app-image",
        "nginx:1.28",
        "--yes",
      );
      stopCaddy = await startFakeCaddyAdmin(join(data, "engine-3", "agent"));
      await promisify(execFile)(
        bin,
        [
          "routes",
          "create",
          "upgrade-site",
          "--project",
          "default",
          "--on",
          last,
          "--domain",
          "files.example.com",
          "--service",
          "upgrade-local",
          "--port",
          "80",
          "--yes",
          "--data-dir",
          data,
        ],
        { env: { ...common, XDG_CONFIG_HOME: join(data, "cli-config") } },
      );
      const shots = process.env["DOCKWELL_DOCKER_UPGRADE_SHOTS"];
      const capture = async (stage: string) => {
        if (!shots) return;
        mkdirSync(shots, { recursive: true });
        for (const colorScheme of ["dark", "light"] as const) {
          await page.emulateMedia({ colorScheme });
          for (const [width, height] of [
            [390, 844],
            [1440, 900],
          ] as const) {
            await atWidth(page, { width, height });
            await page.waitForTimeout(200);
            const focus =
              stage === "pool"
                ? page.getByLabel("Servers per pool per wave")
                : stage === "drain"
                  ? page.getByRole("switch", { name: /Move replicas off first/ })
                  : stage === "gate"
                    ? page.getByRole("button", { name: "Check again" })
                    : stage === "stopped"
                      ? page.getByText(/containers changed/).last()
                      : stage === "waves"
                        ? page.getByText(/pool:upgrades has reached/).first()
                        : stage === "plan"
                          ? page.locator(".plan-engine details[open]").first()
                          : undefined;
            await focus?.evaluate((el) => el.scrollIntoView({ block: "center", behavior: "instant" }));
            await page.screenshot({ path: join(shots, `${stage}-${width}-${colorScheme}.png`) });
          }
        }
      };
      await atWidth(page, { width: 1440, height: 900 });
      const target = servers.map((s) => ids.get(s)).join(",");
      const handoff = spawnSync(
        bin,
        [
          "servers",
          "upgrade-docker",
          "--url",
          origin,
          "--selector",
          "pool:upgrades",
          "--version",
          "27.5.1",
          "--batch",
          "2",
          "--per-pool",
          "2",
          "--pause",
          "30s",
          "--no-canary",
          "--keep-going",
        ],
        { encoding: "utf8", env: common },
      );
      const link = handoff.stderr.match(/https?:\/\/\S+\/fleet-actions\?\S+/)?.[0];
      if (handoff.status !== 4 || !link) throw new Error("the CLI did not hand off to the fleet form");
      await page.goto(link);
      const picker = page.getByRole("combobox", { name: "Docker version" });
      await page.getByRole("button", { name: "Review plan" }).waitFor();
      if (
        (await page.getByLabel("Servers per pool per wave").inputValue()) !== "2" ||
        (await picker.inputValue()) !== "27.5.1" ||
        (await page.getByLabel("Servers in each wave").inputValue()) !== "2" ||
        (await page.getByLabel("Minutes between waves").inputValue()) !== "0.5" ||
        (await page.getByRole("switch", { name: "One server first, on its own" }).isChecked()) ||
        (await page.getByRole("switch", { name: "A step fails" }).count())
      )
        throw new Error("the CLI settings changed in the panel");
      await page.goto(`${origin}/fleet-actions?servers=${ids.get("engine-1")}&action=docker`);
      await page.getByRole("switch", { name: /Move replicas off first/ }).click({ timeout: 15000 });
      await capture("drain");
      await page.goto(`${origin}/fleet-actions?servers=${target}`);
      await page.getByRole("radio", { name: /Upgrade Docker/ }).check();
      await page.getByRole("combobox", { name: "Docker version" }).selectOption("27.5.1", { timeout: 15000 });
      await page.getByLabel("Servers in each wave").fill("3");
      await capture("choose");
      await capture("pool");
      await page.getByRole("button", { name: "Review plan" }).click();
      const plan = page.getByRole("dialog").last();
      await plan
        .getByText(/upgrade-demo keeps serving/)
        .first()
        .waitFor({ timeout: 15000 });
      await plan.getByText(/files.example.com goes down/).waitFor({ timeout: 5000 });
      await plan.getByText(/3 waves.*one server per wave/).waitFor();
      await plan.getByText(/engine-3 waits because pool:upgrades has reached its limit of 1 per wave/).waitFor();
      await capture("waves");
      await plan.locator(".plan-engine summary").first().click();
      await plan
        .getByText(/1 Dockwell service and 0 other containers stop/)
        .first()
        .waitFor();
      const inventory = await plan.locator(".plan-engine details[open]").first().innerText();
      if (!inventory.includes("production") || inventory.includes("env_"))
        throw new Error("inventory must use the environment name");
      await capture("plan");
      step("Docker upgrade: the only other replica stops, so the canary must wait");
      const other = sockets.get("engine-2") ?? "";
      const replica = (await dockerProbe(other)()).find((c) => c.service === name);
      if (!replica) throw new Error("second replica missing");
      await dockerAct(other, replica.id, "stop");
      await page.waitForTimeout(6000);
      await plan
        .getByRole("textbox", { name: /to apply it/ })
        .fill(await plan.locator("#plan-confirm-why code").innerText());
      await plan.getByRole("button", { name: /^Apply plan/ }).click();
      const again = plan.getByRole("button", { name: "Check again" });
      await again.waitFor({ timeout: 155000 });
      await plan.getByRole("link", { name: "Open replicas for upgrade-demo" }).waitFor({ timeout: 10000 });
      if (servers.some((s) => existsSync(join(data, s, "version"))))
        throw new Error("an install ran before the gate opened");
      const gate = plan.locator(".plan-group").first();
      if ((await gate.getByText("Waiting", { exact: true }).count()) !== 1)
        throw new Error("the gate must show Waiting once");
      const href = await gate.getByRole("link", { name: "Open replicas for upgrade-demo" }).getAttribute("href");
      if (!href?.endsWith("#replicas")) throw new Error("the gate must link to Replicas");
      await capture("gate");
      step(
        "Docker upgrade: restore the replica. Its new start time must allow the next wave, but a changed state on the third server must stop it",
      );
      const third = sockets.get("engine-3") ?? "";
      const local = (await dockerProbe(third)()).find((c) => c.service === "upgrade-local");
      if (!local) throw new Error("third server's app is missing");
      await dockerAct(third, local.id, "stop");
      await dockerAct(other, replica.id, "start");
      await page.waitForTimeout(6000);
      await again.click();
      await plan
        .getByText(/containers changed/)
        .first()
        .waitFor({ timeout: 120000 });
      await capture("stopped");
      if (
        !existsSync(join(data, "engine-1", "version")) ||
        !existsSync(join(data, "engine-2", "version")) ||
        existsSync(join(data, "engine-3", "version"))
      )
        throw new Error("the restored replica should pass and the changed state on engine-3 should stop the rollout");
    } catch (err) {
      console.error((await page.locator("body").innerText()).slice(-2500));
      throw err;
    } finally {
      for (const child of children.reverse()) child.kill();
      await stopCaddy?.();
    }
  },
};
