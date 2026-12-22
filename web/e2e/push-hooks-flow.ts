// SPDX-License-Identifier: AGPL-3.0-only

import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { DatabaseSync } from "node:sqlite";

import { BinaryReader, BinaryWriter, WireType } from "@bufbuild/protobuf/wire";
import type { Page, Route } from "playwright-core";

import type { Flow, FlowRun } from "./flows.ts";
import { atWidth, onTop, pastTheEdge } from "./sheets.ts";

const connection = "push-hooks-gitlab";
const app = "push-hooks-web";
const text = WireType.LengthDelimited;

function withTenHooks(body: Uint8Array) {
  const reader = new BinaryReader(body);
  const writer = new BinaryWriter();
  while (reader.pos < reader.len) {
    const start = reader.pos;
    const [field, wire] = reader.tag();
    if (field !== 2 || wire !== text) {
      reader.skip(wire, field);
      writer.raw(body.subarray(start, reader.pos));
      continue;
    }
    const entry = reader.bytes();
    const fields = new BinaryReader(entry);
    let name = "";
    while (fields.pos < fields.len) {
      const [field, wire] = fields.tag();
      if (field === 2 && wire === text) name = fields.string();
      else fields.skip(wire, field);
    }
    const data = new BinaryWriter().raw(entry);
    if (name === connection) {
      for (let i = 1; i <= 9; i++) {
        data
          .tag(13, text)
          .fork()
          .tag(1, text)
          .string(`svc_fixture_${i}`)
          .tag(3, WireType.Varint)
          .bool(true)
          .tag(6, text)
          .string("acme/push-hooks")
          .tag(7, text)
          .string(`ghk_fixture_${i}`)
          .tag(11, text)
          .string(`Fixture app ${i}`)
          .join();
      }
    }
    writer.tag(2, text).bytes(data.finish());
  }
  return writer.finish();
}

function plan(page: Page) {
  return onTop(page.getByRole("dialog").filter({ has: page.getByRole("button", { name: /Apply plan/ }) }));
}

async function applied(page: Page) {
  const done = onTop(page.getByRole("dialog").filter({ has: page.getByRole("button", { name: /^Done/ }) }));
  await done.getByRole("button", { name: /^Done/ }).waitFor({ timeout: 30_000 });
  await done.getByRole("button", { name: /^Done/ }).click();
  await page.locator(".dw-sheet-layer").last().waitFor({ state: "hidden" });
}

async function shots(page: Page, run: FlowRun, overview: string) {
  const dir = process.env["DOCKWELL_PUSH_HOOK_SHOTS"];
  if (!dir) return;
  mkdirSync(dir, { recursive: true });
  const previous = await page.evaluate(() => ({
    theme: localStorage.getItem("dockwell.theme"),
    locale: localStorage.getItem("dockwell.locale"),
  }));
  const viewport = page.viewportSize();
  try {
    for (const locale of ["en", "zh-CN"]) {
      for (const width of [1440, 390]) {
        for (const theme of ["light", "dark"]) {
          let oneHookHeight = 0;
          await atWidth(page, { width, height: width === 390 ? 844 : 960 });
          await page.evaluate(
            ({ locale, theme }) => {
              localStorage.setItem("dockwell.locale", locale);
              localStorage.setItem("dockwell.theme", theme);
            },
            { locale, theme },
          );
          const widenList = async (route: Route) => {
            const response = await route.fetch();
            await route.fulfill({ response, body: Buffer.from(withTenHooks(await response.body())) });
          };
          const providers = /\/dockwell\.v1\.GitProviderService\/ListGitProviders(?:\?|$)/;
          for (const { name, url, selector, ready } of [
            { name: "source", url: overview, selector: "section:has(.app-source-push)", ready: ".push-hook-status" },
            {
              name: "integrations",
              url: `${run.origin}/settings/integrations`,
              selector: `article[aria-label="GitLab ${connection}"]`,
              ready: ".integrations-push-summary",
            },
            {
              name: "integrations-ten",
              url: `${run.origin}/settings/integrations`,
              selector: `article[aria-label="GitLab ${connection}"]`,
              ready: ".integrations-push-summary",
            },
          ]) {
            const ten = name === "integrations-ten";
            if (ten) await page.route(providers, widenList);
            try {
              await page.goto(url);
              const panel = page.locator(selector);
              await panel.locator(ready).waitFor();
              await page.waitForFunction(
                ({ locale, theme }) =>
                  document.documentElement.lang === locale && document.documentElement.dataset["theme"] === theme,
                { locale, theme },
              );
              await page.evaluate(() => document.fonts.ready.then(() => undefined));
              const edge = await pastTheEdge(page);
              if (edge.wider > 0) throw new Error(`${name} overflows ${width} px by ${edge.wider} px: ${edge.what}`);
              if (name !== "source") {
                const height = await panel.evaluate((node) => node.getBoundingClientRect().height);
                if (!ten) oneHookHeight = height;
                else if (Math.abs(height - oneHookHeight) > 1)
                  throw new Error(`ten hooks change the GitLab card height at ${width} px`);
              }
              await panel.evaluate((node) => node.scrollIntoView({ block: "center", inline: "nearest" }));
              await page.screenshot({
                animations: "disabled",
                path: join(dir, `${name}-${locale}-${width}-${theme}.png`),
              });
              if (ten) {
                await panel.locator(ready).filter({ hasText: /10/ }).click();
                await page.getByRole("link", { name: "Fixture app 9", exact: true }).waitFor();
                const listEdge = await pastTheEdge(page);
                if (listEdge.wider > 0)
                  throw new Error(`the ten-hook list overflows ${width} px by ${listEdge.wider} px`);
                await page.screenshot({
                  animations: "disabled",
                  path: join(dir, `integrations-list-ten-${locale}-${width}-${theme}.png`),
                });
              }
            } finally {
              if (ten) await page.unroute(providers, widenList);
            }
          }
        }
      }
    }
  } finally {
    await page.evaluate(({ theme, locale }) => {
      if (theme === null) localStorage.removeItem("dockwell.theme");
      else localStorage.setItem("dockwell.theme", theme);
      if (locale === null) localStorage.removeItem("dockwell.locale");
      else localStorage.setItem("dockwell.locale", locale);
    }, previous);
    if (viewport) await atWidth(page, viewport);
    await page.goto(overview);
  }
}

async function resumeHeldHook(page: Page, run: FlowRun, overview: string) {
  const integrations = `${run.origin}/settings/integrations`;
  const primary = "acme/push-hooks";
  const dir = process.env["DOCKWELL_PUSH_HOOK_RESUME_SHOTS"];
  const db = new DatabaseSync(join(run.data, "control", "state.db"));
  try {
    db.exec("PRAGMA busy_timeout = 5000");
    db.prepare("UPDATE git_hook_registrations SET held = 1 WHERE project_path = ?").run(primary);
    if (dir) {
      const extras = ["acme/new-app", "acme/rotate-app", "acme/old-app"];
      const seed = db.prepare(`INSERT INTO git_hook_registrations
        (hook_id, service_id, connection_id, connection_revision, instance_url, project_path, hook_url,
         remote_id, generation, synced_generation, removing, held, pending_secret)
        SELECT ?, ?, connection_id, connection_revision, instance_url, ?, hook_url || ?,
          ?, 2, ?, ?, 1, ? FROM git_hook_registrations WHERE project_path = ?`);
      const previous = await page.evaluate(() => ({
        locale: localStorage.getItem("dockwell.locale"),
        theme: localStorage.getItem("dockwell.theme"),
      }));
      const viewport = page.viewportSize();
      try {
        mkdirSync(dir, { recursive: true });
        for (const [i, project] of extras.entries()) {
          seed.run(
            `ghk_resume_fixture_${i}`,
            `svc_resume_fixture_${i}`,
            project,
            i,
            i === 0 ? 0 : 10 + i,
            i === 0 ? 0 : 1,
            i === 2 ? 1 : 0,
            i === 1 ? Buffer.from("fixture") : null,
            primary,
          );
        }
        for (const locale of ["en", "zh-CN"]) {
          for (const width of [1440, 390]) {
            for (const theme of ["light", "dark"]) {
              await atWidth(page, { width, height: width === 390 ? 844 : 960 });
              await page.evaluate(
                ({ locale, theme }) => {
                  localStorage.setItem("dockwell.locale", locale);
                  localStorage.setItem("dockwell.theme", theme);
                },
                { locale, theme },
              );
              await page.goto(integrations);
              await page.waitForFunction(
                ({ locale, theme }) =>
                  document.documentElement.lang === locale && document.documentElement.dataset["theme"] === theme,
                { locale, theme },
              );
              await page.getByRole("button", { name: locale === "en" ? "Review resume plan" : "查看恢复计划" }).click();
              const review = page.getByRole("dialog").filter({ has: page.locator(".git-hook-resume-list") });
              await review.getByText(primary, { exact: true }).waitFor();
              await review.getByRole("link", { name: app, exact: true }).waitFor();
              for (const project of extras) await review.getByText(project, { exact: true }).waitFor();
              if (locale === "en") await review.getByText(/replaces the secret on the one already there/).waitFor();
              await page.evaluate(() => document.fonts.ready.then(() => undefined));
              const edge = await pastTheEdge(page);
              if (edge.wider > 0)
                throw new Error(`Resume plan overflows ${width} px by ${edge.wider} px: ${edge.what}`);
              await page.screenshot({
                animations: "disabled",
                path: join(dir, `resume-${locale}-${width}-${theme}.png`),
              });
              await page.keyboard.press("Escape");
              await review.waitFor({ state: "hidden" });
            }
          }
        }
      } finally {
        db.prepare("DELETE FROM git_hook_registrations WHERE hook_id IN (?, ?, ?)").run(
          "ghk_resume_fixture_0",
          "ghk_resume_fixture_1",
          "ghk_resume_fixture_2",
        );
        await page.evaluate(({ locale, theme }) => {
          if (locale === null) localStorage.removeItem("dockwell.locale");
          else localStorage.setItem("dockwell.locale", locale);
          if (theme === null) localStorage.removeItem("dockwell.theme");
          else localStorage.setItem("dockwell.theme", theme);
        }, previous);
        if (viewport) await atWidth(page, viewport);
      }
    }
    await page.goto(overview);
    await page.getByText("Pushes can still deploy with the confirmed secret.").waitFor();
    await page.goto(integrations);
    await page.getByRole("button", { name: "Review resume plan" }).click();
    const review = page.getByRole("dialog", { name: "Resume GitLab webhooks" });
    await review.getByText(primary, { exact: true }).waitFor();
    await review.getByRole("link", { name: app, exact: true }).waitFor();
    await review.getByText("Lift the hold in Dockwell and keep the existing webhook in GitLab.").waitFor();
    await review.getByRole("button", { name: "Apply plan" }).click();
    await review.waitFor({ state: "hidden" });
    await page.getByRole("button", { name: "Review resume plan" }).waitFor({ state: "hidden" });
    const synced = db
      .prepare("SELECT held, generation, synced_generation FROM git_hook_registrations WHERE project_path = ?")
      .get(primary);
    if (synced?.["held"] !== 0 || synced["generation"] !== synced["synced_generation"]) {
      throw new Error("The resume plan did not leave the synchronized hook in place.");
    }
  } finally {
    db.close();
  }
}

export const flow: Flow = {
  order: 17,
  shard: 3,
  async run(page, run) {
    const { origin, step } = run;
    const fake = process.env["DOCKWELL_TEST_GITLAB"];
    if (!fake) throw new Error("The push hooks flow needs the GitLab stand-in.");
    step("Push hooks: connect GitLab and deploy a private repository");
    const seed = await fetch(`${fake}/_git-repo`, {
      method: "POST",
      body: JSON.stringify({
        project: "acme/push-hooks",
        branch: "main",
        extra_branches: ["release"],
        web_url: "https://gitlab.example.com/acme/push-hooks",
        files: { Dockerfile: 'FROM busybox:1.37\nCMD ["sleep", "3600"]\n' },
      }),
    });
    if (!seed.ok) throw new Error(`Could not seed the GitLab fixture: ${seed.status}`);

    await atWidth(page, { width: 1440, height: 960 });
    await page.goto(`${origin}/settings/integrations`);
    const integrations = () => page.getByRole("article", { name: `GitLab ${connection}` });
    await page.getByRole("article", { name: "GitLab", exact: true }).getByRole("button", { name: "Connect" }).click();
    const connect = page.getByRole("dialog", { name: "Connect GitLab" });
    await connect.getByLabel("Name").fill(connection);
    await connect.getByLabel("GitLab URL").fill("https://gitlab.example.com");
    await connect.getByLabel("Access token").fill("glpat-e2e-api");
    await connect.getByRole("button", { name: "Check connection" }).click();
    await connect.getByText("Connected to GitLab").waitFor();
    await connect.getByRole("button", { name: "Review plan" }).click();
    await plan(page).getByRole("button", { name: "Apply plan" }).click();
    await applied(page);
    await integrations().waitFor();

    await page.goto(`${origin}/apps/new?source=git`);
    const create = page.getByRole("dialog", { name: "New app" });
    await create.getByRole("combobox", { name: "Repository" }).click();
    const picked = create.getByRole("listbox", { name: "Repositories" });
    await picked.getByRole("option", { name: /acme\/push-hooks/ }).click();
    await create.getByRole("status", { name: "Build" }).getByText("Dockerfile · busybox:1.37").waitFor({
      timeout: 30_000,
    });
    await create.getByLabel(/^Name/).fill(app);
    await create.getByRole("button", { name: "Review plan" }).click();
    await plan(page).getByRole("button", { name: "Apply plan" }).click();
    const deployed = page.getByRole("dialog", { name: new RegExp(`^${app} is (live|deployed|running)$`) });
    await deployed.getByRole("button", { name: `Open ${app}` }).click({ timeout: 60_000 });
    await page.locator("main").getByRole("link", { name: "Overview", exact: true }).click();
    const overview = page.url();
    const source = page.locator("section:has(.app-source-push)");
    const toggle = source.getByRole("switch", { name: "Deploy on push" });

    step("Push hooks: review registration, receive GitLab's test, and rotate without a secret to paste");
    await toggle.click();
    const confirmTest = () =>
      page.getByRole("dialog", { name: "Send a test push" }).getByRole("button", { name: "Send test push" }).click();
    const turnOn = page.getByRole("dialog", { name: `Turn on deploy on push for ${app}` });
    await turnOn.getByText(/registers a GitLab webhook/).waitFor();
    await turnOn.getByRole("button", { name: "Apply plan" }).click();
    await source.getByText("No pushes yet").waitFor({ timeout: 30_000 });
    if (await page.getByRole("dialog", { name: new RegExp(`Deploy ${app} on push`) }).count()) {
      throw new Error("Managed GitLab registration opened manual setup.");
    }
    await source.getByRole("button", { name: "Send a test" }).click();
    await confirmTest();
    await source.getByText(/^Last delivery accepted/).waitFor({ timeout: 30_000 });
    await source.getByText("refs/heads/main", { exact: true }).waitFor();
    await source.getByRole("button", { name: "Rotate secret" }).click();
    await page
      .getByRole("dialog", { name: `Rotate the push secret for ${app}` })
      .getByRole("button", { name: "Apply plan" })
      .click();
    await page.getByRole("dialog", { name: `Rotate the push secret for ${app}` }).waitFor({ state: "hidden" });
    await source.getByRole("button", { name: "Send a test" }).click();
    await confirmTest();
    await source.getByText("GitLab accepted the test request.").waitFor({ timeout: 30_000 });

    await page.goto(`${origin}/settings/integrations`);
    await integrations().getByRole("button", { name: "1 app deploys on push" }).click();
    const list = page.getByRole("dialog", { name: "Deploy on push" });
    await list.getByRole("link", { name: app }).waitFor();
    await list.getByText(/^Last delivery accepted/).waitFor();
    await list.getByRole("button", { name: "Send a test" }).click();
    await confirmTest();
    await list.getByText("GitLab accepted the test request.").waitFor();
    await list.getByRole("button", { name: "Done" }).click();
    await shots(page, run, overview);

    step("Push hooks: review and resume a synchronized webhook from Integrations");
    await resumeHeldHook(page, run, overview);

    step("Push hooks: turn it off and confirm GitLab removes the project webhook");
    await page.goto(overview);
    await toggle.click();
    await page
      .getByRole("dialog", { name: `Turn off deploy on push for ${app}` })
      .getByRole("button", { name: "Apply plan" })
      .click();
    await page.waitForFunction(
      () => document.querySelector(".app-source-push [role=switch]")?.getAttribute("aria-checked") === "false",
    );
    await page.goto(`${origin}/settings/integrations`);
    await integrations().locator(".integrations-push-summary").waitFor({ state: "hidden", timeout: 30_000 });
    const hooks = await fetch(`${fake}/api/v4/projects/acme%2Fpush-hooks/hooks`, {
      headers: { "PRIVATE-TOKEN": "glpat-e2e-api" },
    });
    if (!hooks.ok || ((await hooks.json()) as unknown[]).length !== 0) {
      throw new Error("The GitLab project still has a registered hook.");
    }

    await integrations().getByRole("button", { name: "Manage" }).click();
    const manage = page.getByRole("dialog", { name: `GitLab connection ${connection}` });
    await manage.getByRole("button", { name: "Remove" }).click();
    await manage.getByRole("button", { name: "Review removal" }).click();
    await onTop(page.getByRole("dialog", { name: "Review plan" }))
      .getByRole("button", { name: `Delete ${connection}` })
      .click();
    await applied(page);
  },
};
