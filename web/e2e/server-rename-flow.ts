// SPDX-License-Identifier: AGPL-3.0-only

// Renaming a server (ADR 0128): Rename in the server's row menu opens a sheet with its
// name selected, which says as it's typed that a name another server has is taken, and
// offers one that's free. Once saved, Servers, the server's page and the command bar
// read the new name without a reload. Then the server's page renames it back from its
// header menu. On the way, the Servers table keeps a long IPv6 address and a long
// name within their column at 1440 px, 1024 px and a phone's width, and says the
// control server's role apart from its state.
//
// With DOCKWELL_E2E_RENAME_SHOTS naming a folder, it saves Servers there at each
// width, before anything is renamed, and the sheet, for a review.

import { type ChildProcess, execFileSync, spawn } from "node:child_process";
import { mkdirSync } from "node:fs";
import { join } from "node:path";

import type { Page } from "playwright-core";

import type { Flow, FlowRun } from "./flows.ts";
import { atWidth } from "./sheets.ts";

const SEEN_WITHIN = 30_000;
/** Documentation ranges (RFC 5737, RFC 3849), as long as the addresses a cloud gives. */
const LONG_IPV6 = "2001:db8:7e92:6700:2a0:98ff:fe27:77cc";
const IPV4 = "198.51.100.7";
const RENAMED = "web-renamed";

function fail(message: string): never {
  throw new Error(message);
}

interface Listed {
  id: string;
  name: string;
  controlServer?: boolean;
  connection?: string;
}

export async function serverRenameFlow(
  page: Page,
  { origin, step, bin, data, env }: Pick<FlowRun, "origin" | "step" | "bin" | "data" | "env">,
): Promise<void> {
  const cli = (...args: string[]) =>
    execFileSync(bin, [...args, "--data-dir", data, "--log-format", "json"], {
      encoding: "utf8",
      env: {
        ...process.env,
        ...env,
        USER: "mira",
        DOCKWELL_URL: "",
        DOCKWELL_TOKEN: "",
        XDG_CONFIG_HOME: join(data, "cli-config"),
      },
    });
  cli("login", "--local");
  const list = () => (JSON.parse(cli("servers", "list", "--json")) as { servers?: Listed[] }).servers ?? [];

  step("server rename: a second server, each with an address as long as a cloud's");
  let agent: ChildProcess | undefined;
  if (!list().some((s) => !s.controlServer)) {
    // Run alone (--flow server-rename), the fleet has one server: another joins, as the health flow's does.
    const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1];
    const agentData = join(data, "rename-agent");
    const clean = { ...process.env, ...env, DOCKWELL_DATA_DIR: "", DOCKWELL_URL: "", DOCKWELL_TOKEN: "" };
    if (ticket) {
      execFileSync(bin, ["join", "--data-dir", agentData, "--name", "second", ticket], {
        encoding: "utf8",
        env: clean,
      });
      agent = spawn(bin, ["run", "--data-dir", agentData, "--log-format", "json"], { stdio: "ignore", env: clean });
    }
  }
  const control = list().find((s) => s.controlServer) ?? fail(`no control server: ${JSON.stringify(list())}`);
  const other = list().find((s) => !s.controlServer);
  const original = control.name;
  try {
    cli("servers", "set-public-address", control.id, "--address", IPV4, "--yes");
    if (other) cli("servers", "set-public-address", other.id, "--address", LONG_IPV6, "--yes");

    step("server rename: Servers keeps each address and name within its column, with the role apart");
    const shots = process.env["DOCKWELL_E2E_RENAME_SHOTS"];
    if (shots) mkdirSync(shots, { recursive: true });
    const widths = [1440, 1024, 390];
    const at = async (width: number) => {
      await atWidth(page, { width, height: width === 390 ? 844 : 900 });
      await page.goto(`${origin}/servers?closed=true`);
      await page.getByText(control.name, { exact: true }).first().waitFor({ timeout: SEEN_WITHIN });
      if (other) await page.getByText(other.name, { exact: true }).first().waitFor({ timeout: SEEN_WITHIN });
    };
    if (shots) {
      // Two servers with names and addresses as long as a cloud's, then with short names, as most are.
      for (const width of widths) {
        await at(width);
        await shoot(page, shots, `servers-2-long-${width}`);
      }
      cli("servers", "rename", original, "--name", "web-1", "--yes");
      for (const width of widths) {
        await atWidth(page, { width, height: width === 390 ? 844 : 900 });
        await page.goto(`${origin}/servers?closed=true`);
        await page.getByText("web-1", { exact: true }).first().waitFor({ timeout: SEEN_WITHIN });
        await shoot(page, shots, `servers-2-short-${width}`);
      }
      cli("servers", "rename", "web-1", "--name", original, "--yes");
    }
    for (const width of widths) {
      await at(width);
      const wide = await page.evaluate(() => document.documentElement.scrollWidth);
      if (wide > width) fail(`at ${width} px, Servers runs ${wide - width} px past the window`);
      if (width === 390) continue;
      const table = page.getByRole("table", { name: /^Servers/ });
      if (other)
        await table.locator(".middle-name-tail", { hasText: LONG_IPV6.slice(-9) }).waitFor({ timeout: SEEN_WITHIN });
      // Every cell's content ends within its cell: nothing is wider than its box without being cut to it,
      // and the address says itself whole on hover.
      const past = await page.evaluate(() =>
        [...document.querySelectorAll<HTMLElement>(".servers-list-table td")].flatMap((cell) => {
          const edge = cell.getBoundingClientRect().right + 0.5;
          return (
            [cell, ...cell.querySelectorAll<HTMLElement>("*")]
              // What MiddleName measures with is out of sight, and cut to its box.
              .filter((el) => !el.closest(".middle-name-probe"))
              .filter((el) => {
                const style = getComputedStyle(el);
                const spills =
                  style.display !== "inline" && style.overflowX === "visible" && el.scrollWidth > el.clientWidth + 1;
                return spills || el.getBoundingClientRect().right > edge;
              })
              .map((el) => `${el.className || el.tagName}: ${el.textContent}`)
          );
        }),
      );
      if (past.length > 0) fail(`at ${width} px, these run out of their cells: ${past.join("; ")}`);
      if (other) {
        const address = table.locator(".servers-table-address").filter({ hasText: LONG_IPV6.slice(-9) });
        if ((await address.getAttribute("title")) !== LONG_IPV6) fail("the IPv6 address has no tooltip of it whole");
        await table.getByRole("button", { name: `Copy ${LONG_IPV6}` }).waitFor({ state: "attached" });
      }
      // Shortened in sight, the name still reads whole, as a row's checkbox is named by it.
      await table.getByRole("checkbox", { name: control.name, exact: true }).waitFor();
      const status = table.getByRole("row", { name: new RegExp(control.name) }).locator(".servers-table-status");
      await status.getByText("Control server", { exact: true }).waitFor();
      if ((await status.locator(".dw-status").first().textContent())?.includes("Control server"))
        fail("the control server's role still runs on from its state");
    }

    step("server rename: Rename in the row menu opens a small sheet that Escape closes, back on the menu's button");
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/servers?closed=true`);
    const table = page.getByRole("table", { name: /^Servers/ });
    const opener = table.getByRole("button", { name: `Actions for ${original}` });
    await opener.click();
    await page.getByRole("menuitem", { name: "Rename" }).click();
    await page.getByRole("dialog", { name: "Rename server" }).waitFor();
    await page.keyboard.press("Escape");
    await page.getByRole("dialog", { name: "Rename server" }).waitFor({ state: "hidden" });
    await page.waitForFunction(
      (name) => document.activeElement?.getAttribute("aria-label") === name,
      `Actions for ${original}`,
      { timeout: SEEN_WITHIN },
    );

    step("server rename: Rename in the row menu checks the name as it's typed");
    await table.getByRole("button", { name: `Actions for ${original}` }).click();
    await page.getByRole("menuitem", { name: "Rename" }).click();
    const sheet = page.getByRole("dialog", { name: "Rename server" });
    const field = sheet.getByRole("textbox", { name: "Name" });
    await field.waitFor();
    // Which server, under the title, whole to a screen reader, never broken inside its name.
    await sheet.locator(".dw-sheet-head .dw-sr").getByText(original, { exact: true }).waitFor({ state: "attached" });
    const heading = await sheet.locator(".dw-sheet-head").boundingBox();
    if (!heading || heading.height > 120) fail(`the sheet's heading is ${heading?.height} px tall`);
    if ((await field.inputValue()) !== original) fail(`the field starts as ${await field.inputValue()}`);
    const selected = await field.evaluate((el: HTMLInputElement) => (el.selectionEnd ?? 0) - (el.selectionStart ?? 0));
    if (selected !== original.length) fail("the current name isn't selected to type over");
    const rename = sheet.getByRole("button", { name: "Rename", exact: true });
    if (await rename.isEnabled()) fail("Rename is offered before the name changed");
    if (other) {
      await field.fill(other.name.toUpperCase());
      await sheet.getByText(`Another server is named ${other.name}.`).waitFor();
      if (await rename.isEnabled()) fail("Rename is offered for a name another server has");
      await sheet.getByRole("button", { name: `Use ${other.name}-2` }).waitFor();
    }
    await field.fill("web_");
    await sheet.getByText("Start and end it with a letter or a digit.").waitFor();
    await field.fill("Web Renamed");
    if ((await field.inputValue()) !== RENAMED) fail(`"Web Renamed" reads as ${await field.inputValue()}`);
    await sheet.getByText("Free", { exact: true }).waitFor();
    if (shots) await shoot(page, shots, "rename-sheet-1440");
    await rename.click();
    await sheet.waitFor({ state: "hidden", timeout: SEEN_WITHIN });

    step("server rename: Servers, the server's page and the command bar read the new name at once");
    await table.getByRole("row", { name: new RegExp(RENAMED) }).waitFor({ timeout: SEEN_WITHIN });
    await page.goto(`${origin}/servers/${control.id}`);
    await page.getByRole("heading", { level: 1, name: RENAMED }).waitFor({ timeout: SEEN_WITHIN });
    await page.keyboard.press("Control+k");
    const bar = page.getByRole("dialog", { name: "Command bar" });
    await bar.getByRole("option", { name: `Terminal on ${RENAMED}`, exact: true }).waitFor({ timeout: SEEN_WITHIN });
    await page.keyboard.press("Escape");
    await bar.waitFor({ state: "hidden" });
    const renamed = list().find((s) => s.id === control.id)?.name;
    if (renamed !== RENAMED) fail(`the API reads it as ${renamed}`);

    step("server rename: the server's page renames it back from its Settings tab, and Activity has both");
    await page
      .getByRole("navigation", { name: /^Server / })
      .getByRole("link", { name: "Settings", exact: true })
      .click();
    const settingsPanel = page.getByRole("region", { name: "Server settings" });
    await settingsPanel.getByRole("button", { name: "Rename", exact: true }).click();
    const back = page.getByRole("dialog", { name: "Rename server" });
    await back.getByRole("textbox", { name: "Name" }).fill(original);
    if (shots) {
      // The server's page keeps its sheet open as the window narrows to a phone's.
      await atWidth(page, { width: 390, height: 844 });
      await shoot(page, shots, "rename-sheet-390");
      await atWidth(page, { width: 1440, height: 900 });
    }
    // Enter saves, as in any one-field form.
    await back.getByRole("textbox", { name: "Name" }).press("Enter");
    await back.waitFor({ state: "hidden", timeout: SEEN_WITHIN });
    await page.getByRole("heading", { level: 1, name: original }).waitFor({ timeout: SEEN_WITHIN });
    await page.goto(`${origin}/activity`);
    await page.getByText(`Renamed ${original} to ${RENAMED}`).first().waitFor({ timeout: SEEN_WITHIN });
    await page.getByText(`Renamed ${RENAMED} to ${original}`).first().waitFor({ timeout: SEEN_WITHIN });

    if (shots) {
      // Eight servers, for the shots alone, as make e2e's later flows count the fleet. Each joins and never
      // starts, so reads as waiting for its agent; some have addresses, one a name as long as a name goes.
      step("server rename: shots of Servers with eight servers");
      const longest = "eu-central-ams-worker-pool-a-0001-b0c1d2e3f4a5b6c7d8e9f0a1b2c3d";
      const more: [string, string][] = [
        ["web-3", "198.51.100.23"],
        ["web-4", "198.51.100.24"],
        ["db-1", "2001:db8:7e92:6700::51"],
        ["cache-1", ""],
        ["edge-ams-1", "2001:db8:7e92:6700:2a0:98ff:fe27:9a01"],
        ["long-1", "198.51.100.200"],
      ];
      const clean = { ...process.env, ...env, DOCKWELL_DATA_DIR: "", DOCKWELL_URL: "", DOCKWELL_TOKEN: "" };
      for (const [name] of more) {
        const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1] ?? fail("no ticket");
        execFileSync(bin, ["join", "--data-dir", join(data, `shot-${name.slice(0, 12)}`), "--name", name, ticket], {
          encoding: "utf8",
          env: clean,
        });
      }
      // A join keeps 56 characters of a hostname; a rename, by name, gives the 63 a name may have.
      cli("servers", "rename", "long-1", "--name", longest, "--yes");
      more[more.length - 1] = [longest, "198.51.100.200"];
      for (const [name, address] of more) {
        const joined = list().find((s) => s.name === name) ?? fail(`${name} didn't join`);
        if (address) cli("servers", "set-public-address", joined.id, "--address", address, "--yes");
      }
      // Each state a row can be in, with what runs there: apps on the two that run, the control server
      // cordoned, and the second's agent stopped, so it reads down.
      for (const [app, on] of [
        ["shop-web", control.id],
        ["shop-worker", control.id],
        ["blog", other?.id ?? control.id],
      ] as const) {
        cli("services", "create", app, "--project", "default", "--on", on, "--app-image", "nginx:1.27-alpine", "--yes");
      }
      cli("servers", "cordon", "--server-ids", control.id, "--yes");
      if (agent && other) {
        agent.kill("SIGKILL");
        for (let i = 0; i < 200; i++) {
          if (list().find((s) => s.id === other.id)?.connection !== "CONNECTION_CONNECTED") break;
          await page.waitForTimeout(300);
        }
      }
      for (const width of widths) {
        await atWidth(page, { width, height: width === 390 ? 844 : 900 });
        await page.goto(`${origin}/servers?closed=true`);
        await page.getByText("web-4", { exact: true }).first().waitFor({ timeout: SEEN_WITHIN });
        if (width !== 390) await page.getByText("shop-web", { exact: false }).first().waitFor({ timeout: SEEN_WITHIN });
        await shoot(page, shots, `servers-8-${width}`);
      }
    }
  } finally {
    // Later flows see the fleet as it was, and the agent this flow started stops whatever failed.
    agent?.kill("SIGKILL");
    const undo = [
      () => cli("servers", "set-public-address", control.id, "--yes"),
      () => other && cli("servers", "set-public-address", other.id, "--ipv6", "--yes"),
      () =>
        list().find((s) => s.id === control.id)?.name !== original &&
        cli("servers", "rename", control.id, "--name", original, "--yes"),
    ];
    for (const step of undo) {
      try {
        step();
      } catch (err) {
        console.error(`server rename: couldn't put the fleet back: ${String(err)}`);
      }
    }
  }
}

/** Saves the page as it is, light and dark, for a review: only when asked, as make e2e doesn't. */
async function shoot(page: Page, folder: string | undefined, name: string): Promise<void> {
  if (!folder) return;
  await page.waitForTimeout(300);
  for (const scheme of ["light", "dark"] as const) {
    await page.emulateMedia({ colorScheme: scheme });
    // Past the theme's transitions, so no control is caught between the two.
    await page.waitForTimeout(600);
    await page.screenshot({ path: join(folder, `${name}-${scheme}.png`), fullPage: true });
  }
  await page.emulateMedia({ colorScheme: "light" });
}

/** Where sign-in.ts runs this among the flows (flows.ts): after the labels flow, which ends as it began. */
export const flow: Flow = { order: 82.6, shard: 2, run: (page, run) => serverRenameFlow(page, run) };
