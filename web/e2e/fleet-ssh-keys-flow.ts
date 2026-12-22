// SPDX-License-Identifier: AGPL-3.0-only

import { type ChildProcess, execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import type { Flow } from "./flows.ts";
import { atWidth, onTop } from "./sheets.ts";

const servers = ["key-east", "key-west"];
const oldKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOo8aYl+Fb2y0L53TbVo7kP1E9qnqqVxYz8SSpBBt+/G old workstation";
const nextKey = oldKey.replace("IOo8", "IEo8").replace("old workstation", "new workstation");
const fingerprint = (line: string) =>
  `SHA256:${createHash("sha256")
    .update(Buffer.from(line.split(" ")[1] ?? "", "base64"))
    .digest("base64")
    .replace(/=+$/, "")}`;
function put(dir: string, name: string, data: string, mode = 0o600) {
  const path = join(dir, name);
  mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
  writeFileSync(path, data, { mode });
}
function journal(dir: string, key: string) {
  const entry = {
    MESSAGE: `Accepted publickey for backups from 203.0.113.7 port 54321 ssh2: ED25519 ${fingerprint(key)}`,
    _UID: "0",
    _PID: "101",
    SYSLOG_IDENTIFIER: "sshd",
    __REALTIME_TIMESTAMP: String(Date.now() * 1000),
  };
  put(dir, "usr/bin/journalctl", `#!/bin/sh\necho '${JSON.stringify(entry)}'\n`, 0o755);
}
function setup(dir: string, port: number) {
  put(
    dir,
    "etc/passwd",
    `backups:x:${process.getuid?.()}:${process.getgid?.()}:backup:/backups:/bin/sh\nsshd:x:105:105::/run/sshd:/bin/false\n`,
  );
  put(dir, "etc/group", "");
  put(dir, "etc/shadow", "backups:active:0\n");
  put(dir, "etc/ssh/sshd_config", "");
  put(dir, "backups/.ssh/authorized_keys", `${oldKey}\n`);
  put(dir, "proc/uptime", "100.00 0");
  put(dir, "proc/net/tcp", "header\n");
  put(
    dir,
    "usr/sbin/sshd",
    `#!/bin/sh
if [ "$1" = "-V" ]; then echo OpenSSH_9.6; exit 0; fi
cat <<END
port ${port}
listenaddress 0.0.0.0:${port}
authorizedkeysfile .ssh/authorized_keys
authorizedkeyscommand none
pubkeyauthentication yes
passwordauthentication yes
authenticationmethods any
END
`,
    0o755,
  );
  journal(dir, oldKey);
}

// The server only accepts the reviewed public key for PK_OK. Supply the
// stand's matching socket, monitor, challenge process and journal separately.
function prove(dir: string, port: number, challenge: string, key: string) {
  put(dir, "proc/stat", `btime ${Math.floor(Date.now() / 1000) - 101}\n`);
  put(dir, "proc/100/comm", "sshd");
  for (const [pid, parent, uid, title] of [
    [101, 100, 0, "backups [priv]"],
    [102, 101, 1000, "backups@pts/4"],
  ] as const) {
    put(dir, `proc/${pid}/stat`, `${pid} (sshd) S ${parent}${" 0".repeat(17)} 10100`);
    put(dir, `proc/${pid}/comm`, "sshd");
    put(dir, `proc/${pid}/status`, `Uid: ${uid}\n`);
    put(dir, `proc/${pid}/cmdline`, `sshd: ${title}\0`);
    const folder = join(dir, `proc/${pid}/fd`);
    if (!existsSync(folder)) {
      mkdirSync(folder);
      symlinkSync("socket:[1002]", join(folder, "3"));
    }
  }
  put(dir, "proc/101/task/101/children", "103");
  put(dir, "proc/103/stat", "103 (sh) S 101");
  put(dir, "proc/103/cmdline", `/bin/sh\0-c\0sleep 65; :\0${challenge}\0`);
  journal(dir, key);
  put(
    dir,
    "proc/net/tcp",
    `header\n 0: 0500000A:${port.toString(16).padStart(4, "0")} 077100CB:D431 01 00000000:00000000 00:00000000 00000000 0 0 1002\n`,
  );
}
export const flow: Flow = {
  order: 9899,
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

    const probes = new Map<string, number>();
    try {
      cli("login", "--local");
      step("SSH rotation: two servers join with an old key");
      for (const server of servers) {
        const dir = join(data, server);
        mkdirSync(dir, { recursive: true });
        const allowed = join(dir, "accepted.pub");
        writeFileSync(allowed, nextKey);
        const probe = spawn(join(root, "sftpserve"), ["127.0.0.1:0", allowed], {
          stdio: ["ignore", "pipe", "inherit"],
        });
        children.push(probe);
        const port = await new Promise<number>((resolve, reject) => {
          probe.stdout?.once("data", (data: Buffer) => resolve(Number(data.toString().split(" ")[0]?.split(":")[1])));
          probe.once("exit", () => reject(new Error("SSH probe listener exited")));
        });
        probes.set(server, port);
        setup(dir, port);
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

        const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1];
        if (!ticket) throw new Error("the control plane did not create an enrollment ticket");
        const agent = join(dir, "agent");
        execFileSync(bin, ["join", "--data-dir", agent, "--name", server, ticket], {
          env: { ...common, DOCKWELL_DATA_DIR: "" },
        });
        children.push(
          spawn(bin, ["run", "--data-dir", agent, "--log-format", "json"], {
            stdio: "ignore",
            env: {
              ...common,
              DOCKWELL_DATA_DIR: "",
              DOCKWELL_TEST: "1",
              DOCKWELL_TEST_TOOLS: dir,
              DOCKER_HOST: `unix://${socket}`,
            },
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
      const capture = async (stage: string) => {
        const out = process.env["DOCKWELL_SSH_KEY_SHOTS"];
        if (!out) return;
        mkdirSync(out, { recursive: true });
        for (const colorScheme of ["light", "dark"] as const) {
          await page.emulateMedia({ colorScheme });
          for (const [width, height] of [
            [390, 844],
            [1440, 900],
          ] as const) {
            await atWidth(page, { width, height });
            const focus = stage === "choose" ? page.getByLabel("OpenSSH public key") : page.getByRole("dialog").last();
            await focus.evaluate((el) => el.scrollIntoView({ block: "center", behavior: "instant" }));
            await page.waitForTimeout(300);
            await page.screenshot({ path: join(out, `${stage}-${width}-${colorScheme}.png`) });
          }
        }
      };
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/fleet-actions?servers=${[...ids.values()].join(",")}`);
      await page.getByRole("radio", { name: /Rotate an SSH key/ }).check();
      await page.getByRole("combobox", { name: "Account", exact: true }).selectOption("backups");
      await page.getByLabel("OpenSSH public key").fill(nextKey);
      await page.getByText(fingerprint(nextKey), { exact: false }).first().waitFor();
      await capture("choose");
      await page.getByRole("button", { name: "Review plan" }).click();
      const plan = onTop(page.getByRole("dialog"));
      const apply = plan.getByRole("button", { name: /^Apply plan/ });
      await apply.waitFor();
      await capture("review");
      for (const [stage, key] of [
        ["rotate", nextKey],
        ["undo", oldKey],
      ] as const) {
        step(`SSH keys: ${stage} requires a fresh proof on each server`);
        if (stage === "undo") await plan.getByRole("button", { name: /^Undo/ }).click();
        await apply.waitFor();
        const typed = plan.getByRole("textbox", { name: /to apply it/ });
        if (await typed.count()) await typed.fill(await plan.locator("#plan-confirm-why code").innerText());
        for (const server of servers) writeFileSync(join(data, server, "accepted.pub"), key);
        await apply.click();
        for (const [i, server] of servers.entries()) {
          await plan.getByRole("button", { name: "Copy Dockwell command" }).waitFor({ timeout: 20_000 });
          await plan.getByText(`Use SSH directly on ${server}`).click();
          const copy = plan.getByRole("button", { name: `Copy SSH command for ${server}` });
          await copy.waitFor({ timeout: 20000 });
          await plan.getByText(`${i} of 2 proven`).waitFor();
          await plan.getByLabel("Local key path").fill("~/.ssh/work laptop");
          const proofText = await plan.innerText();
          if (
            !proofText.includes("-o HostName=") ||
            !proofText.includes("work laptop") ||
            !proofText.includes("--prove")
          )
            throw new Error("Missing proof destination, key path or CLI command");
          if (stage === "undo" && !proofText.includes("To undo, sign in with this key."))
            throw new Error("Unnamed undo identity");
          if (!i) await capture(stage);
          const challenge = (await plan.innerText()).match(/dockwell-key-[A-Za-z0-9]+/)?.[0];
          if (!challenge) throw new Error("No SSH login challenge");
          prove(join(data, server), probes.get(server) ?? 0, challenge, key);
        }
        await plan.getByText("2 of 2 proven").waitFor({ timeout: 20000 });
        for (const server of servers) {
          const content = readFileSync(join(data, server, "backups/.ssh/authorized_keys"), "utf8");
          if (content !== `${key}\n`) throw new Error(`Unexpected ${stage} result on ${server}`);
        }
      }
      await capture("done");

      step("SSH keys: single-server password removal is a reviewed change");
      const server = "key-east";
      const file = join(data, server, "backups/.ssh/authorized_keys");
      writeFileSync(file, `${oldKey}\n${nextKey}\n`);
      const keys = onTop(page.getByRole("dialog", { name: /SSH keys on/ }));
      const openKeys = async () => {
        await page.goto(`${origin}/servers/${ids.get(server)}/firewall#ssh`);
        await page
          .getByRole("region", { name: "SSH", exact: true })
          .getByRole("button", { name: "Keys", exact: true })
          .click();
        await keys.getByRole("combobox", { name: "Account", exact: true }).selectOption("backups");
      };
      await openKeys();
      await keys.getByText(/Choose an unrestricted key to keep before/).waitFor();
      await keys.getByRole("switch", { name: "Verify password sign-in instead" }).click();
      await keys
        .getByRole("listitem")
        .filter({ hasText: "new workstation" })
        .getByRole("button", { name: "Remove key" })
        .click();
      await apply.waitFor();
      if (readFileSync(file, "utf8") !== `${oldKey}\n${nextKey}\n`)
        throw new Error("The server card wrote before approval");
      const confirm = plan.getByRole("textbox", { name: /to apply it/ });
      if (await confirm.count()) await confirm.fill(await plan.locator("#plan-confirm-why code").innerText());
      // Fail only the last connection-settings check, after commit. A
      // fresh passkey on the server card must authorize the eventual retry.
      const daemon = join(data, server, "usr/sbin/sshd");
      const normal = readFileSync(daemon, "utf8");
      const checks = join(data, server, "rotation-checks");
      writeFileSync(
        daemon,
        normal.replace(
          "cat <<END",
          `case "$*" in
        *user=backups,addr=127.0.0.1,host=127.0.0.1,*)
          echo check >>"${checks}"
          if [ "$(wc -l <"${checks}")" -eq 3 ]; then echo "Cannot check SSH login rules" >&2; exit 1; fi;;
      esac
      cat <<END`,
        ),
      );
      await apply.click();
      await plan
        .getByText(/Cannot check SSH login rules/)
        .first()
        .waitFor({ timeout: 20_000 });
      writeFileSync(daemon, normal);
      if (readFileSync(file, "utf8") !== `${oldKey}\n${nextKey}\n`) throw new Error("Failed final check removed a key");
      step("SSH keys: a failed final check waits for a passkey on Retry");
      await plan.getByRole("button", { name: /^Done/ }).click();
      await plan.waitFor({ state: "hidden" });
      await page.reload();
      await openKeys();
      await keys.getByRole("link", { name: /backups/ }).waitFor();
      await capture("recovery");
      await keys.getByRole("button", { name: "Retry", exact: true }).click();
      await keys.getByRole("button", { name: "Retry", exact: true }).waitFor({ state: "hidden" });
      for (let i = 0; i < 50 && readFileSync(file, "utf8") !== `${oldKey}\n`; i++) await page.waitForTimeout(200);
      if (readFileSync(file, "utf8") !== `${oldKey}\n`)
        throw new Error("Password removal did not preserve the old identity");
    } catch (error) {
      console.error((await page.locator("body").innerText()).slice(-2600));
      throw error;
    } finally {
      for (const child of children.reverse()) child.kill();
      await page.emulateMedia({ colorScheme: "light" });
    }
  },
};
