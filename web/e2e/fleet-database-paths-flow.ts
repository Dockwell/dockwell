// SPDX-License-Identifier: AGPL-3.0-only

// A PostgreSQL on one server that an app on another reads (ADR 0134): the Servers
// page's private network card lists each database path, its servers as links, with
// its round trip or what stops it, and a pair's round trip through the tunnel. The
// fake engine has no private network, so the mesh is answered by hand, for two
// servers the fleet really has.

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import type { Flow } from "./flows.ts";
import { setLocale } from "./phone-zh.ts";
import { atWidth, onTop, pastTheEdge } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

interface Listed {
  id: string;
  name?: string;
  connection?: string;
}

export const flow: Flow = {
  order: 30.6,
  async run(page, { origin, step, shoot, bin, data, env }) {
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
    const list = () => (JSON.parse(cli("servers", "list", "--json")) as { servers?: Listed[] }).servers ?? [];
    cli("login", "--local");
    const primary = list()[0];
    if (!primary) throw new Error("the database paths flow needs a primary server");
    const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1];
    if (!ticket) throw new Error("the database paths flow needs a join ticket");
    execFileSync(bin, ["join", "--data-dir", join(data, "paths-agent"), "--name", "vps-2", ticket], {
      encoding: "utf8",
      env: { ...shell, DOCKWELL_DATA_DIR: "" },
    });
    const second = list().find((s) => s.name === "vps-2");
    if (!second) throw new Error("vps-2 did not appear after join");
    // A name of its own for the primary while this flow runs, as its own is the
    // machine's; the flows after this one have it back.
    const original = primary.name ?? primary.id;
    const appServer = "web-1";
    cli("servers", "rename", primary.id, "--name", appServer, "--yes");
    try {
      const path = /\/dockwell\.v1\.ServerService\/GetServerMesh(\?|$)/;
      const seconds = Math.floor(Date.now() / 1000);
      const peer = (id: string, name: string) =>
        Buffer.concat([
          bytes(1, id),
          bytes(2, name),
          bytes(3, number(1, seconds - 30)),
          number(4, 4096),
          number(5, 8192),
          number(8, 1),
          bytes(9, "public_ipv4"),
          number(680, 1200),
        ]);
      // blog in shop / production reads shared-db in data / production: from the
      // primary, checked at 0.8 ms, and from a third server with no working path to it.
      // A fourth reads a database with a long name that came back at another address,
      // whose row carries Redeploy, which mustn't pass the card's edge on a phone.
      const portPath = (
        server: string,
        serverName: string,
        rtt: number,
        problem: number,
        database = "shared-db",
        port = 5432,
        engine = 0,
      ) =>
        Buffer.concat([
          bytes(1, "blog"),
          bytes(2, "shop"),
          bytes(3, "production"),
          bytes(4, server),
          bytes(5, serverName),
          bytes(6, database),
          bytes(7, "data"),
          bytes(8, "production"),
          bytes(9, second.id),
          bytes(10, "vps-2"),
          number(11, port),
          number(12, 1),
          ...(rtt ? [number(13, rtt)] : []),
          ...(problem ? [number(14, problem)] : []),
          bytes(15, database === "shared-db" ? "database" : database),
          bytes(16, "svc_paths_blog"),
          bytes(17, `svc_paths_${database}`),
          ...(engine ? [number(681, engine)] : []),
        ]);
      const near = portPath(primary.id, appServer, 800, 0);
      const far = portPath("srv_paths_vps3", "vps-3", 0, 2);
      const reporting = "reporting-database-for-the-analytics-team";
      const taken = portPath("srv_paths_vps4", "vps-4", 0, 5, reporting);
      // And a fifth, refused on the database's port, whose action is a link (the third check's C8).
      const refused = portPath("srv_paths_vps5", "vps-5", 0, 3);
      const sliceTwo = [
        portPath(primary.id, appServer, 900, 0, "shared-mysql", 3306, 2),
        portPath(primary.id, appServer, 900, 0, "shared-mariadb", 3306, 3),
        portPath(primary.id, appServer, 900, 0, "shared-mongo", 27017, 6),
        portPath(primary.id, appServer, 900, 0, "shared-clickhouse", 8123, 7),
        portPath(primary.id, appServer, 900, 0, "shared-clickhouse", 9000, 7),
      ];
      const app = Buffer.concat([
        bytes(1, primary.id),
        bytes(2, appServer),
        bytes(3, "10.111.255.1"),
        bytes(4, "10.112.0.0/20"),
        bytes(5, "192.0.2.10:51820"),
        bytes(6, "running"),
        bytes(8, peer(second.id, "vps-2")),
        // First, so a phone's full-page shot has it above the fixed bars at the bottom.
        bytes(680, taken),
        bytes(680, refused),
        bytes(680, near),
        ...sliceTwo.map((row) => bytes(680, row)),
      ]);
      const db = Buffer.concat([
        bytes(1, second.id),
        bytes(2, "vps-2"),
        bytes(3, "10.111.255.2"),
        bytes(4, "10.112.16.0/20"),
        bytes(5, "192.0.2.20:51820"),
        bytes(6, "running"),
        bytes(8, peer(primary.id, appServer)),
        // Both ends report the path; the card lists it once.
        bytes(680, near),
        bytes(680, far),
      ]);
      await page.route(path, (route) =>
        route.fulfill({
          status: 200,
          contentType: "application/proto",
          body: Buffer.concat([bytes(3, app), bytes(3, db)]),
        }),
      );
      try {
        for (const width of [1440, 1024, 390]) {
          step(`database paths: at ${width} px Servers lists each path with its servers as links and its round trip`);
          await atWidth(page, { width, height: width === 390 ? 844 : 900 });
          // The list filtered to vps-2, whose row has no address: web-1's would be the
          // machine the test runs on.
          await page.goto(`${origin}/servers?q=vps-2`);
          const mesh = page.getByRole("region", { name: "Private network" });
          const paths = mesh.locator("details", { has: page.getByText("Database paths", { exact: true }) });
          const rows = paths.getByRole("listitem");
          await rows.first().waitFor({ timeout: 20_000 });
          const expectedPaths = 4 + sliceTwo.length;
          if ((await rows.count()) !== expectedPaths) {
            throw new Error(`Database paths lists ${await rows.count()} paths, expected ${expectedPaths}`);
          }
          const reached = rows.filter({ hasText: `on ${appServer} reaches shared-db` });
          const text = (await reached.textContent())?.replace(/\s+/g, " ").trim();
          if (
            text !==
            `blog in shop / production on ${appServer} reaches shared-db in data / production on vps-2, port 5432 · 0.8 ms`
          ) {
            throw new Error(`a checked database path reads "${text}"`);
          }
          await rows.filter({ hasText: "on vps-3 reaches" }).getByText("No working path", { exact: true }).waitFor();
          // The action stays inside the card, in its line or, on a phone, below it.
          const redeploy = rows
            .filter({ hasText: "on vps-4 reaches" })
            .getByRole("button", { name: `Redeploy ${reporting}` });
          await redeploy.waitFor();
          const [button, card] = await Promise.all([redeploy.boundingBox(), paths.boundingBox()]);
          if (!button || !card || button.x + button.width > card.x + card.width + 0.5) {
            throw new Error(`Redeploy ${reporting} passes the card's edge at ${width} px`);
          }
          // A link alone on its line on a phone is a 44 px target.
          const logs = rows
            .filter({ hasText: "on vps-5 reaches" })
            .getByRole("link", { name: "Open shared-db's logs" });
          const target = await logs.boundingBox();
          if (!target || (width === 390 && target.height < 43.5)) {
            throw new Error(`Open shared-db's logs is ${target?.height ?? 0} px tall at ${width} px`);
          }
          for (const [name, id] of [
            [appServer, primary.id],
            ["vps-2", second.id],
          ] as const) {
            const href = await reached.getByRole("link", { name, exact: true }).getAttribute("href");
            if (href !== `/servers/${id}`) throw new Error(`${name} in a database path links to ${href}`);
          }
          const edge = await pastTheEdge(page);
          if (edge.wider > 0) throw new Error(`Servers is ${edge.wider} px past the edge at ${width} px: ${edge.what}`);
        }
        await shoot(page, "fleet-database-paths-servers");
        step("database paths: each shared engine shows its port, including both ClickHouse ports");
        const newEngines = page.locator("details", { has: page.getByText("Database paths", { exact: true }) });
        for (const [engine, port] of [
          ["MySQL", 3306],
          ["MariaDB", 3306],
          ["MongoDB", 27017],
          ["ClickHouse", 8123],
          ["ClickHouse", 9000],
        ] as const) {
          await newEngines
            .getByRole("listitem")
            .filter({ hasText: engine })
            .filter({ hasText: `port ${port}` })
            .waitFor();
        }
        // A row with its action fits at both widths, in both themes, in English and Chinese, and is shot in each
        // language, at every width and in both themes, as shoot does (the re-check's R4).
        for (const locale of [null, "zh-CN"] as const) {
          await setLocale(page, locale);
          for (const colorScheme of ["light", "dark"] as const) {
            await page.emulateMedia({ colorScheme });
            for (const width of [1440, 390]) {
              step(`database paths: at ${width} px, ${colorScheme}, ${locale ?? "en"}, a row with Redeploy fits`);
              await atWidth(page, { width, height: width === 390 ? 844 : 900 });
              await page.goto(`${origin}/servers?q=vps-2`);
              const card = page.locator("details", {
                has: page.getByText(locale ? "数据库路径" : "Database paths", { exact: true }),
              });
              await card
                .getByRole("listitem")
                .filter({ hasText: "vps-4" })
                .getByRole("button")
                .waitFor({ timeout: 20_000 });
              const edge = await pastTheEdge(page);
              if (edge.wider > 0)
                throw new Error(`Servers is ${edge.wider} px past the edge at ${width} px: ${edge.what}`);
              await shoot(page, `cross-server-s2-${locale ?? "en"}-${colorScheme}-${width}`);
            }
          }
          await page.emulateMedia({ colorScheme: null });
          // The server the search opened sits over the list's foot on a phone: closed, the card's rows show.
          const close = page.getByRole("button", { name: /^(Close|关闭) vps-2$/ });
          if (await close.isVisible()) await close.click();
          // A phone's full-page shot draws the fixed tab bar over the card's foot: it's off while it shoots, each
          // time a width puts it back. The panel's policy drops a style sheet a test adds; a style a script sets
          // stands, as shoot's own hiding does.
          await page.evaluate(() => {
            const hide = () => {
              for (const nav of document.querySelectorAll("nav.tabbar")) {
                if (nav instanceof HTMLElement) nav.style.visibility = "hidden";
              }
            };
            hide();
            const watch = new MutationObserver(hide);
            watch.observe(document.body, { childList: true, subtree: true });
            (window as unknown as { dwTabbarWatch?: MutationObserver }).dwTabbarWatch = watch;
          });
          try {
            await shoot(page, `fleet-database-paths-action-${locale ?? "en"}`);
          } finally {
            await page.evaluate(() => {
              (window as unknown as { dwTabbarWatch?: MutationObserver }).dwTabbarWatch?.disconnect();
              for (const nav of document.querySelectorAll("nav.tabbar")) {
                if (nav instanceof HTMLElement) nav.style.visibility = "";
              }
            });
          }
        }
        await setLocale(page, null);

        await setLocale(page, "zh-CN");
        try {
          for (const width of [1440, 1024, 390]) {
            step(`database paths: at ${width} px the card reads in Chinese`);
            await atWidth(page, { width, height: width === 390 ? 844 : 900 });
            const card = page.locator("details", { has: page.getByText("数据库路径", { exact: true }) });
            await card
              .getByRole("listitem")
              .filter({
                hasText: `${appServer} 上 shop / production 中的 blog 连接 vps-2 上 data / production 中的 shared-db，端口 5432`,
              })
              .waitFor({ timeout: 20_000 });
            await card.getByText("没有可用的路径", { exact: true }).waitFor();
            const edge = await pastTheEdge(page);
            if (edge.wider > 0)
              throw new Error(`Servers in Chinese is ${edge.wider} px past the edge at ${width} px: ${edge.what}`);
          }
          await shoot(page, "fleet-database-paths-servers-zh");
        } finally {
          await setLocale(page, null);
        }

        step("database paths: a pair says its round trip through the tunnel");
        await atWidth(page, { width: 1440, height: 900 });
        const mesh = page.getByRole("region", { name: "Private network" });
        const pair = mesh.getByRole("listitem").filter({
          has: page.getByRole("button", { name: `${appServer} and vps-2` }),
        });
        await pair.getByRole("button", { name: `${appServer} and vps-2` }).click();
        const trip = pair.locator("dt", { hasText: "Round trip" });
        await trip.waitFor({ timeout: 20_000 });
        const said = (await trip.locator("xpath=following-sibling::dd[1]").textContent())?.trim();
        if (said !== "1.2 ms") throw new Error(`a pair's round trip reads "${said}"`);

        step("database paths: a server in a path opens its own page");
        const paths = mesh.locator("details", { has: page.getByText("Database paths", { exact: true }) });
        await paths
          .getByRole("listitem")
          .filter({ hasText: `on ${appServer} reaches shared-db` })
          .getByRole("link", { name: "vps-2", exact: true })
          .click();
        await page.waitForURL(new RegExp(`/servers/${second.id}(\\?|$)`), { timeout: 20_000 });
      } finally {
        await page.unroute(path);
      }

      step("database paths: the second server leaves the fleet");
      await page.goto(`${origin}/servers/${second.id}`);
      await page.getByRole("button", { name: "Actions for vps-2" }).click();
      await page.getByRole("menuitem", { name: "Remove from fleet" }).click();
      const plan = onTop(page.getByRole("dialog", { name: "Review plan" }));
      const leave = plan.getByRole("button", { name: "Remove vps-2" });
      await leave.waitFor({ timeout: 20_000 });
      await leave.click();
      const done = page.getByRole("dialog").last().getByRole("button", { name: "Done", exact: true });
      await done.waitFor({ timeout: 60_000 });
      await done.click();
      await page.waitForURL(/\/servers(\?|$)/, { timeout: 20_000 });
      if (list().some((s) => s.id === second.id)) throw new Error(`vps-2 (${second.id}) is still listed after removal`);
    } finally {
      cli("servers", "rename", primary.id, "--name", original, "--yes");
    }
  },
};
