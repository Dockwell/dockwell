// SPDX-License-Identifier: AGPL-3.0-only

// A server's Firewall tab, read-only: what filters its traffic, and the ports
// Docker publishes. Under DOCKWELL_TEST the agent runs none of the machine's own
// tools, only the stand-ins hostTools writes: a ufw that answers as Ubuntu's does
// after ufw allow OpenSSH and ufw allow "Nginx Full", and an nft with nothing in
// its ruleset. Nothing is changed by looking (ADR 0052).

import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";

import type { Page } from "playwright-core";
import type { Flow } from "./flows.ts";
import { ownServerPath } from "./own-server.ts";
import { atWidth, onTop } from "./sheets.ts";
import { toolboxTools } from "./toolbox-flow.ts";

/** ufw status verbose as ufw prints it, its rows "%-26s %-12s%-26s", app profiles named after their ports. */
const ufwStatus = [
  "Status: active",
  "Logging: on (low)",
  "Default: deny (incoming), allow (outgoing), disabled (routed)",
  "New profiles: skip",
  "",
  "To                         Action      From",
  "--                         ------      ----",
  "22/tcp (OpenSSH)           ALLOW IN    Anywhere",
  "80,443/tcp (Nginx Full)    ALLOW IN    Anywhere",
  "22/tcp (OpenSSH (v6))      ALLOW IN    Anywhere (v6)",
  "80,443/tcp (Nginx Full (v6)) ALLOW IN    Anywhere (v6)",
  "",
].join("\n");

/**
 * sshd -T on an Ubuntu 24.04 cloud image whose cloud-init turned passwords off, cut to what the agent reads,
 * with SSH on port, where the stand listens (#850's review, L1).
 */
const sshdT = (port: number) =>
  [
    `port ${port}`,
    "permitrootlogin without-password",
    "pubkeyauthentication yes",
    "passwordauthentication no",
    "kbdinteractiveauthentication no",
    "authorizedkeyscommand none",
    "gssapiauthentication no",
    "",
  ].join("\n");

/** fail2ban-client 1.0.2 with an sshd jail that reads the journal and bans two addresses. */
const fail2banClient = `state="$0.bans"
first=198.51.100.77
second=192.0.2.211
bans="$first $second"
if [ -f "$state" ]; then bans=$(cat "$state"); fi
config="$(dirname "$0")/../../etc/fail2ban/jail.d/dockwell.conf"
case "$*" in
version) echo 1.0.2 ;;
ping) echo 'Server replied: pong' ;;
status)
  if [ -f "$config" ] && grep -q '^enabled = false$' "$config"; then
    printf 'Status\\n|- Number of jail:\\t0\\n\`- Jail list:\\t\\n'
  else
    printf 'Status\\n|- Number of jail:\\t1\\n\`- Jail list:\\tsshd\\n'
  fi ;;
"status sshd") set -- $bans; printf 'Status for the jail: sshd\\n|- Filter\\n|  |- Currently failed:\\t1\\n|  |- Total failed:\\t27\\n|  \`- Journal matches:\\t_SYSTEMD_UNIT=sshd.service + _COMM=sshd\\n\`- Actions\\n   |- Currently banned:\\t%s\\n   |- Total banned:\\t5\\n   \`- Banned IP list:\\t%s\\n' "$#" "$bans" ;;
"get sshd maxretry") echo 5 ;;
"get sshd findtime") echo 600 ;;
"get sshd bantime") echo 3600 ;;
-t) echo "OK: configuration test is successful" ;;
reload) echo OK ;;
"get sshd ignoreip") echo '127.0.0.0/8 ::1' ;;
"get sshd banip --with-time")
  for addr in $bans; do
    case "$addr" in
      "$first") printf '%s \\t2026-11-08 03:10:00 + 3600 = 2026-11-08 04:10:00\\n' "$addr" ;;
      "$second") printf '%s \\t2026-11-08 02:40:00 + 3600 = 2026-11-08 03:40:00\\n' "$addr" ;;
      *) printf '%s \\t2026-11-08 03:20:00 + 3600 = 2026-11-08 04:20:00\\n' "$addr" ;;
    esac
  done ;;
"set sshd banip "*)
  printf '%s %s\\n' "$bans" "$4" > "$state"
  echo 1 ;;
"set sshd unbanip "*)
  for addr in $bans; do if [ "$addr" != "$4" ]; then printf '%s ' "$addr"; fi; done > "$state"
  echo 1 ;;
*) echo "Invalid command ($*)" >&2; exit 255 ;;
esac
`;

/**
 * Writes stand-ins for the server's own tools into dir, laid out as the paths
 * they stand in for, for DOCKWELL_TEST_TOOLS, and returns dir: ufw and nft;
 * sshd, with the files it reads under etc/ssh; and fail2ban-client.
 */
export function hostTools(dir: string, sshPort = 22): string {
  const sbin = join(dir, "usr", "sbin");
  const bin = join(dir, "usr", "bin");
  const ssh = join(dir, "etc", "ssh");
  for (const d of [sbin, bin, join(ssh, "sshd_config.d"), join(dir, "etc", "fail2ban", "jail.d")]) {
    mkdirSync(d, { recursive: true });
  }
  writeFileSync(join(sbin, "ufw"), `#!/bin/sh\ncat <<'EOF'\n${ufwStatus}EOF\n`, { mode: 0o755 });
  writeFileSync(join(sbin, "nft"), `#!/bin/sh\necho '{"nftables": []}'\n`, { mode: 0o755 });
  writeFileSync(
    join(sbin, "sshd"),
    `#!/bin/sh\ncase "$1" in\n-T) cat <<'EOF'\n${sshdT(sshPort)}EOF\n;;\n-V) echo 'OpenSSH_9.6p1 Ubuntu-3ubuntu13.5, OpenSSL 3.0.13 30 Jan 2024' >&2 ;;\nesac\n`,
    { mode: 0o755 },
  );
  writeFileSync(
    join(ssh, "sshd_config"),
    "Include /etc/ssh/sshd_config.d/*.conf\nKbdInteractiveAuthentication no\nUsePAM yes\n",
  );
  writeFileSync(join(ssh, "sshd_config.d", "50-cloud-init.conf"), "PasswordAuthentication no\n");
  writeFileSync(join(bin, "fail2ban-client"), `#!/bin/sh\n${fail2banClient}`, { mode: 0o755 });
  // systemd as the init, and its systemctl, which answers exactly what the system
  // services reader asks (ADR 0067) with the agent's fixtures. Anything else, as SSH's
  // socket or the firewall's reverts ask, reads as no systemctl at all, rather than as
  // a systemctl that answers wrongly.
  mkdirSync(join(dir, "run", "systemd", "system"), { recursive: true });
  mkdirSync(join(dir, "usr", "bin"), { recursive: true });
  const fix = resolve("internal/agent/system/testdata/systemd");
  // A restart or a start of nginx.service, the fixtures' failed unit, leaves it running, as the
  // system services flow's action does (ADR 0082); its journal says why it failed.
  const state = join(dir, "var", "lib", "stand");
  mkdirSync(state, { recursive: true });
  mkdirSync(join(dir, "run", "systemd", "journal"), { recursive: true });
  writeFileSync(
    join(dir, "usr", "bin", "systemctl"),
    [
      "#!/bin/sh",
      'case "$1 $2" in',
      `"list-units --type=service") cat '${fix}/list-units.txt' ;;`,
      `"list-unit-files --type=service") cat '${fix}/list-unit-files.txt' ;;`,
      `"show --property=Id,"*) if [ -e '${state}/nginx.running' ]; then sed '/^Id=nginx.service$/,/^$/{s/^ActiveState=.*/ActiveState=active/;s/^SubState=.*/SubState=running/;s/^Result=.*/Result=success/}' '${fix}/show.txt'; else cat '${fix}/show.txt'; fi ;;`,
      `"restart --no-pager"|"start --no-pager") touch '${state}/nginx.running' ;;`,
      '"--version ") echo "systemd 259" ;;',
      `"show --property=FragmentPath") case "$5" in dockwell-toolbox-*.service) if [ -f '${dir}/etc/systemd/system/'"$5" ]; then echo "/etc/systemd/system/$5"; fi ;; *) exit 127 ;; esac ;;`,
      '"show --property=UnitPath") echo "/etc/systemd/system /run/systemd/system /usr/lib/systemd/system" ;;',
      `"show --property=DropInPaths") case "$5" in dockwell-toolbox-*.service) if [ -f '${dir}/etc/systemd/system/'"$5" ]; then echo "/usr/lib/systemd/system/service.d/10-restart.conf"; fi ;; *) exit 127 ;; esac ;;`,
      '"daemon-reload ") exit 0 ;;',
      '"enable --"|"start --"|"disable --"|"stop --") case "$3" in dockwell-toolbox-*.service) exit 0 ;; *) exit 127 ;; esac ;;',
      '*) echo "systemctl: not found" >&2; exit 127 ;;',
      "esac",
      "",
    ].join("\n"),
    { mode: 0o755 },
  );
  const entry = (cursor: string, pid: string, message: string) =>
    `{"__CURSOR":"${cursor}","__REALTIME_TIMESTAMP":"1762963200000000","_SYSTEMD_UNIT":"${pid === "1" ? "init.scope" : "nginx.service"}","_PID":"${pid}","PRIORITY":"${pid === "1" ? "3" : "6"}","MESSAGE":"${message}"}`;
  writeFileSync(
    join(state, "journal"),
    `${[
      entry("c3", "1", "nginx.service: Failed with result 'exit-code'."),
      entry("c2", "4242", "nginx: configuration file /etc/nginx/nginx.conf test failed"),
      entry("c1", "4242", "nginx: [emerg] unknown directive in /etc/nginx/sites-enabled/default:12"),
    ].join("\n")}\n`,
  );
  // A follow reads what's written to follow as it comes, as journald gives it (ADR 0067).
  writeFileSync(join(state, "follow"), "");
  writeFileSync(
    join(dir, "usr", "bin", "journalctl"),
    `#!/bin/sh\ncase " $* " in\n*" --follow "*) exec tail -n 0 -F '${state}/follow' ;;\n*" --after-cursor="*) exit 0 ;;\nesac\ncat '${state}/journal'\n`,
    { mode: 0o755 },
  );
  toolboxTools(dir);
  return dir;
}

interface FirewallFlowOptions {
  /** The environment the binary runs with, which names the stand-ins' folder. */
  env?: NodeJS.ProcessEnv;
  origin: string;
  step: (message: string) => void;
  shoot: (page: Page, name: string) => Promise<void>;
}

function fail(message: string): never {
  throw new Error(message);
}

export async function firewallFlow(page: Page, { origin, step, shoot, env }: FirewallFlowOptions) {
  step("a server's Firewall tab says what filters its traffic, read-only, and what Docker publishes past it");
  // The run has a second server by now, with no agent connected: read the control server's.
  const link = await ownServerPath(page, origin);
  await page.goto(`${origin}${link}`);
  await page
    .getByRole("navigation", { name: /^Server / })
    .getByRole("link", { name: "Firewall" })
    .click();
  await page.waitForFunction((to) => window.location.pathname === to, `${link}/firewall`);
  // ufw's app profiles read as the ports they allow, as ufw status verbose says them.
  const ufw = page.getByRole("region", { name: "ufw" });
  await ufw.waitFor({ timeout: 15_000 });
  await ufw
    .getByRole("row", { name: /22\/tcp \(OpenSSH\)/ })
    .first()
    .waitFor();
  await ufw
    .getByRole("row", { name: /80,443\/tcp \(Nginx Full\)/ })
    .first()
    .waitFor();
  if ((await page.getByText(/Nothing filters what comes in/).count()) > 0) {
    fail("the Firewall tab says nothing filters, beside ufw");
  }
  if ((await page.getByRole("alert").count()) > 0) {
    fail(`the Firewall tab says something went wrong: ${await page.getByRole("alert").first().innerText()}`);
  }
  await shoot(page, "server-firewall");

  step("SSH and fail2ban say how people sign in and whom fail2ban bans, as each runs, read-only");
  const ssh = page.getByRole("region", { name: "SSH" });
  await ssh.getByText("Password login").waitFor({ timeout: 15_000 });
  const sshText = await ssh.innerText();
  // The card says whose word its values are, and never that the sshd that listens has read them.
  for (const want of [
    "Off",
    "50-cloud-init.conf, line 1",
    "Keys only",
    "sshd's default",
    "OpenSSH_9.6p1",
    "These are what sshd's files say; sshd uses what it read",
  ]) {
    if (!sshText.includes(want)) fail(`the SSH card doesn't say ${want}: ${sshText}`);
  }
  const f2b = page.getByRole("region", { name: "Fail2ban" });
  await f2b.getByText("198.51.100.77").waitFor({ timeout: 15_000 });
  const f2bText = await f2b.innerText();
  for (const want of ["Running", "sshd", "5 failed sign-ins in 10 min · bans for 1 hour", "192.0.2.211"]) {
    if (!f2bText.includes(want)) fail(`the fail2ban card doesn't say ${want}: ${f2bText}`);
  }
  await shoot(page, "server-firewall-access");

  step("the SSH jail is set from the Fail2ban card, with a passkey, and written to Dockwell's own file");
  await f2b.getByRole("button", { name: "Edit the sshd jail" }).click();
  const jail = page.getByRole("dialog", { name: /^(The sshd jail|Protect SSH)$/ });
  const tries = jail.getByLabel("Failed sign-ins that ban an address");
  await tries.fill("3");
  await jail.getByRole("button", { name: "Review plan" }).click();
  const jailPlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await jailPlan.getByRole("button", { name: /Apply plan/ }).click();
  // The browser's virtual authenticator gives the passkey a jail takes; no timer follows.
  // The first of these is the sheet's ×, which closes it as it applies, so the card reads again as it ends.
  await page
    .getByRole("button", { name: /^(Done|Close)$/ })
    .first()
    .click({ timeout: 30_000 });
  const tools = env?.["DOCKWELL_TEST_TOOLS"];
  if (tools) {
    const written = readFileSync(join(tools, "etc", "fail2ban", "jail.d", "dockwell.conf"), "utf8");
    if (!written.includes("[sshd]") || !written.includes("maxretry = 3")) fail(`Dockwell's jail file reads ${written}`);
  }
  await f2b.getByText("Dockwell writes this jail.").waitFor({ timeout: 15_000 });
  await atWidth(page, { width: 390, height: 844 });
  await f2b.scrollIntoViewIfNeeded();
  const wide = await page.evaluate(() => document.documentElement.scrollWidth);
  if (wide > 390) fail(`the Firewall tab is ${wide} px wide on a 390 px phone`);
  await shoot(page, "server-firewall-access-phone");
  await atWidth(page, { width: 1440, height: 900 });

  step(
    "a rule of Dockwell's own applies with a passkey, waits for you to say you can still reach the server, and stays",
  );
  const rules = page.getByRole("region", { name: "Dockwell's rules" });
  await rules.getByRole("button", { name: "Add a rule" }).click();
  const add = page.getByRole("dialog", { name: "Add a firewall rule" });
  await add.getByLabel("Port").fill("8443");
  await add.getByRole("button", { name: "Review plan" }).click();
  const plan = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await plan.getByRole("button", { name: /Apply plan/ }).click();
  // The browser's virtual authenticator gives the passkey the change takes. Then the server waits.
  const keep = page.getByRole("button", { name: "Keep the change" });
  await keep.waitFor({ timeout: 30_000 });
  // The test names SSH's port where the server has an SSH server, and none where it has none, as here.
  const test = await page.getByText(/^Open a new SSH session /).innerText();
  if (!test.includes("with your key")) fail(`the confirmation's test says ${test}`);
  await shoot(page, "server-firewall-confirm");
  await keep.click();
  await page.getByRole("button", { name: "Keep the change" }).waitFor({ state: "detached", timeout: 15_000 });
  await page
    .getByRole("button", { name: /^(Done|Close)$/ })
    .first()
    .click();
  await rules.getByRole("row", { name: /8443\/tcp/ }).waitFor({ timeout: 15_000 });
}

/** Where sign-in.ts runs this among the flows, on the fake engine (flows.ts). */
export const flow: Flow = { order: 88, shard: 1, run: (page, run) => firewallFlow(page, run) };
