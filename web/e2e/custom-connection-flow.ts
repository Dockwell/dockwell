// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync } from "node:child_process";
import { join } from "node:path";
import type { Locator } from "playwright-core";

import type { Flow } from "./flows.ts";

const connection = "e2e-custom-api";
const before = "e2e-custom-private-first";
const after = "e2e-custom-private-next";
const fileBefore = Buffer.from("e2e-file-first\0");
const fileAfter = Buffer.from("e2e-file-next\0");
const mountPath = "/etc/example/credential.json";
const defaultPath = `/run/secrets/${connection}/credential`;

function assertRedacted(text: string) {
  const values = [
    before,
    after,
    ...[fileBefore, fileAfter].flatMap((file) => [file.toString().trimEnd().slice(0, -1), file.toString("base64")]),
  ];
  if (values.some((value) => text.includes(value))) {
    throw new Error("a Custom connection secret reached a page or command output");
  }
}

async function applyPlan(plan: Locator, needs: string[]) {
  const apply = plan.getByRole("button", { name: /Apply plan/ });
  await apply.waitFor({ timeout: 20_000 });
  for (const name of needs) await plan.getByText(name, { exact: true }).first().waitFor();
  assertRedacted(await plan.innerText());
  await apply.click();
  const done = plan.getByRole("button", { name: "Done" });
  await done.waitFor({ timeout: 30_000 });
  assertRedacted(await plan.innerText());
  await done.click();
}

async function fitsPhone(dialog: Locator) {
  const overflow = await dialog.evaluate((sheet) => {
    const boxes = [
      sheet,
      ...sheet.querySelectorAll(
        ".connection-sheet, .custom-connection-field, .custom-connection-actions, .dw-sheet-foot",
      ),
    ];
    return Math.max(
      document.documentElement.scrollWidth - window.innerWidth,
      ...boxes.map((b) => b.scrollWidth - b.clientWidth),
    );
  });
  if (overflow > 1) throw new Error(`a Custom connection sheet scrolls ${overflow} px horizontally at 390 px`);
}

export const flow: Flow = {
  order: 99,
  shard: 3,
  run: async (page, { origin, bin, data, env, step }) => {
    const cli = (args: string[], input?: string) =>
      execFileSync(bin, [...args, "--data-dir", data, "--log-format", "json"], {
        encoding: "utf8",
        input,
        env: {
          ...process.env,
          ...env,
          USER: "mira",
          DOCKWELL_URL: "",
          DOCKWELL_TOKEN: "",
          XDG_CONFIG_HOME: join(data, "cli-config"),
        },
      });

    step("custom connections: create from a template and review a redacted plan");
    cli(["login", "--local"]);
    const fleet = JSON.parse(cli(["servers", "list", "--json"])) as {
      servers: { id: string; controlServer?: boolean }[];
    };
    const control = fleet.servers.find((s) => s.controlServer)?.id;
    if (!control) throw new Error("the control server is absent");
    for (const app of ["custom-reader", "custom-worker"]) {
      cli([
        "services",
        "create",
        app,
        "--project",
        "default",
        "--on",
        control,
        "--app-image",
        "example.com/sample:1",
        "-y",
      ]);
    }

    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto(`${origin}/connections`);
    const add = page.getByRole("button", { name: "Add connection", exact: true });
    const tile = page.getByRole("button", { name: "Custom", exact: true });
    await Promise.race([add.waitFor({ timeout: 20_000 }), tile.waitFor({ timeout: 20_000 })]);
    if (await add.isVisible()) await add.click();
    await tile.click();
    const editor = page.getByRole("dialog", { name: "Add a Custom connection" });
    await editor.getByLabel("Name", { exact: true }).fill("E2E Custom API");
    await editor.getByLabel("Start with").selectOption({ label: "Database URL" });
    const databasePreview = editor.getByLabel("Template preview");
    await databasePreview.waitFor();
    if ((await databasePreview.textContent()) !== "postgres://:••••@:/") {
      throw new Error("the Database URL preset has no composed URL");
    }
    await editor.getByLabel("Start with").selectOption({ label: "Service account file" });
    await editor.getByLabel("Field 1 type").waitFor();
    await editor.getByLabel("Field 1 file").waitFor();
    await editor.getByLabel("Start with").selectOption({ label: "API key" });
    await editor.getByLabel("Field 1 value").fill(before);
    await editor.getByRole("button", { name: "Add field" }).click();
    await editor.getByLabel("Field 2 name").fill("credential");
    await editor.getByLabel("Field 2 type").selectOption({ label: "File" });
    await editor.getByLabel("Field 2 file").setInputFiles({
      name: "credential.json",
      mimeType: "application/octet-stream",
      buffer: fileBefore,
    });
    await editor.getByRole("button", { name: "Add template" }).click();
    await editor.getByLabel("Template 1 environment name").fill("COMPOSED_KEY");
    await editor.getByLabel("Template 1", { exact: true }).fill("ref:{{{api_key}}}");
    await editor.getByRole("button", { name: "Advanced" }).click();
    await editor.getByRole("switch", { name: "Allow multiple apps" }).click();
    await editor.getByRole("button", { name: "Review plan" }).click();
    const plan = page.locator(".plan-sheet");
    await applyPlan(plan, []);
    await page.getByRole("heading", { level: 1, name: connection }).waitFor({ timeout: 20_000 });
    await page.getByText("Secret is set", { exact: true }).waitFor();
    await page.getByText("File is set", { exact: true }).waitFor();

    step("custom connections: map a field, a file and a template from Variables");
    const apps = JSON.parse(cli(["services", "list", "--json"])) as {
      services: { id: string; resource: { name: string } }[];
    };
    const reader = apps.services.find((s) => s.resource.name === "custom-reader");
    if (!reader) throw new Error("the Custom connection's app is absent");
    await page.goto(`${origin}/apps/${reader.id}/environment`);
    await page.getByRole("button", { name: "Add from a connection" }).click();
    const mapping = page.getByRole("dialog", { name: "Add from a connection" });
    await mapping.getByLabel("Connection", { exact: true }).selectOption(connection);
    const alias = mapping.getByLabel("api_key", { exact: true });
    if ((await alias.inputValue()) !== "E2E_CUSTOM_API_API_KEY")
      throw new Error("the field has no environment default");
    await alias.fill("APP_TOKEN");
    const path = mapping.getByLabel("credential mount path");
    if ((await path.inputValue()) !== defaultPath) throw new Error("the file's default mount path is missing");
    await path.fill(mountPath);
    await mapping.getByLabel("credential path variable").fill("CREDENTIAL_FILE");
    const template = mapping.getByLabel("Template 1", { exact: true });
    await template.fill("{missing}");
    if (!(await mapping.getByRole("button", { name: "Review plan" }).isDisabled())) {
      throw new Error("a template can read a missing field");
    }
    await template.fill("ref:{{{api_key}}}");
    const preview = mapping.getByLabel("Template preview");
    await preview.waitFor();
    if ((await preview.textContent()) !== "ref:{••••}") throw new Error("the preview doesn't mask the secret");
    await mapping.getByRole("button", { name: "Review plan" }).click();
    await applyPlan(plan, ["APP_TOKEN", "COMPOSED_KEY", mountPath]);
    const envRow = page.getByRole("row", { name: /APP_TOKEN/ });
    await envRow.getByRole("link", { name: `From ${connection}` }).waitFor();
    assertRedacted(await envRow.innerText());

    assertRedacted(
      cli([
        "connections",
        "connect-custom",
        "--project",
        "default",
        "--app",
        "custom-worker",
        "--connection",
        connection,
        "--fields",
        "api_key=APP_TOKEN",
        "-y",
      ]),
    );

    step("custom connections: rotate the file and template credential in both apps");
    await page.goto(`${origin}/connections/${connection}`);
    await page.getByRole("button", { name: "Change", exact: true }).click();
    const editing = page.getByRole("dialog", { name: `Connection ${connection}` });
    if ((await editing.getByLabel("Field 1 value").inputValue()) !== "")
      throw new Error("the editor loaded a saved secret");
    await editing.getByLabel("Field 1 value").fill(after);
    if ((await editing.getByLabel("Field 2 file").inputValue()) !== "") {
      throw new Error("the editor loaded a saved file");
    }
    await editing.getByLabel("Field 2 file").setInputFiles({
      name: "credential.json",
      mimeType: "application/octet-stream",
      buffer: fileAfter,
    });
    await editing.getByRole("button", { name: "Review plan" }).click();
    await applyPlan(plan, ["custom-reader", "custom-worker", "api_key secret", "credential file"]);
    assertRedacted(await page.locator("main").innerText());
    assertRedacted(cli(["connections", "list", "--json"]));

    step("custom connections: disconnect removes the mapping through a plan");
    await page.getByRole("button", { name: "Disconnect custom-reader" }).click();
    await applyPlan(plan, ["APP_TOKEN", mountPath]);
    await page.getByRole("link", { name: "custom-reader", exact: true }).waitFor({ state: "hidden" });

    step("custom connections: the editor and Variables picker fit a 390 px phone");
    await page.setViewportSize({ width: 390, height: 844 });
    await page.getByRole("button", { name: "Change", exact: true }).click();
    await editing.getByLabel("Field 1 value").waitFor();
    await fitsPhone(editing);
    await editing.getByRole("button", { name: "Cancel" }).click();
    await editing.waitFor({ state: "hidden" });
    await page.goto(`${origin}/apps/${reader.id}/environment`);
    await page.getByRole("button", { name: "Import or connect" }).click();
    await page.getByRole("menuitem", { name: "Add from a connection" }).click();
    await mapping.getByLabel("api_key", { exact: true }).waitFor();
    await fitsPhone(mapping);
    await mapping.getByRole("button", { name: "Cancel" }).click();
    await mapping.waitFor({ state: "hidden" });
    await page.setViewportSize({ width: 1440, height: 900 });

    step("custom connections: the CLI can save and list a Custom connection");
    const listed = cli(
      ["connections", "create", "e2e-custom-cli", "--kind", "custom", "--custom-fields", "-", "-y"],
      JSON.stringify({
        name: "credential",
        type: "CONNECTION_CUSTOM_TYPE_FILE",
        fileValue: fileAfter.toString("base64"),
      }),
    );
    assertRedacted(listed);
    const current = cli(["connections", "list", "--json"]);
    assertRedacted(current);
    const custom = JSON.parse(current) as { connections: { name: string; custom?: { fields: { set?: boolean }[] } }[] };
    if (!custom.connections.find((c) => c.name === "e2e-custom-cli")?.custom?.fields[0]?.set) {
      throw new Error("the CLI's Custom connection file is absent");
    }
  },
};
