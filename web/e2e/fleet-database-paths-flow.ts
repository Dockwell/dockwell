// SPDX-License-Identifier: AGPL-3.0-only

// A PostgreSQL on one server that an app on another reads (ADR 0134): the Servers
// page's private network card lists each database path, its servers as links, with
// its round trip or what stops it, and a pair's round trip through the tunnel. The
// fake engine has no private network, so the mesh is answered by hand, for two
// servers the fleet really has.

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import type { Page } from "playwright-core";

import type { Flow, FlowRun } from "./flows.ts";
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
  shard: 2,
  async run(page, run) {
    const { origin, step, shoot, bin, data, env } = run;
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
    const appServer = "hz-1";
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
      const cachePaths = [
        portPath(primary.id, appServer, 800, 0, "shared-redis", 6379, 4),
        portPath(primary.id, appServer, 1800, 0, "shared-valkey", 6380, 5),
      ];
      const app = Buffer.concat([
        bytes(1, primary.id),
        bytes(2, appServer),
        bytes(3, "192.0.2.100"),
        bytes(4, "198.51.100.0/24"),
        bytes(5, "192.0.2.10:51820"),
        bytes(6, "running"),
        bytes(8, peer(second.id, "vps-2")),
        // First, so a phone's full-page shot has it above the fixed bars at the bottom.
        ...cachePaths.map((row) => bytes(680, row)),
        bytes(680, taken),
        bytes(680, refused),
        bytes(680, near),
        ...sliceTwo.map((row) => bytes(680, row)),
      ]);
      const db = Buffer.concat([
        bytes(1, second.id),
        bytes(2, "vps-2"),
        bytes(3, "192.0.2.101"),
        bytes(4, "203.0.113.0/24"),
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
          const expectedPaths = 4 + sliceTwo.length + cachePaths.length;
          if ((await rows.count()) !== expectedPaths) {
            throw new Error(`Database paths lists ${await rows.count()} paths, expected ${expectedPaths}`);
          }
          const reached = rows.filter({ hasText: `on ${appServer} reaches shared-db` });
          const text = (await reached.locator(".mesh-port-path").textContent())?.replace(/\s+/g, " ").trim();
          if (
            text !==
            `blog in shop / production on ${appServer} reaches shared-db in data / production on vps-2, port 5432`
          ) {
            throw new Error(`a checked database path reads "${text}"`);
          }
          await reached.getByText("0.8 ms", { exact: true }).waitFor();
          for (const [name, href] of [
            ["blog", "/apps/svc_paths_blog"],
            ["shared-db", "/databases/svc_paths_shared-db"],
          ]) {
            const link = await reached.getByRole("link", { name, exact: true }).getAttribute("href");
            if (link !== href) throw new Error(`${name} in a database path links to ${link}`);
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
              for (const [engine, port, delay] of [
                ["Redis", 6379, "0.8"],
                ["Valkey", 6380, "1.8"],
              ] as const) {
                const cache = card.getByRole("listitem").filter({ hasText: engine });
                await cache.getByText(String(port), { exact: false }).waitFor();
                const latency = (await cache.locator(".mesh-port-latency").textContent())?.trim();
                if (!latency?.startsWith(locale ? "往返" : "Round trip") || !latency.includes(delay)) {
                  throw new Error(`${engine}'s round trip reads "${latency}"`);
                }
              }
              const edge = await pastTheEdge(page);
              if (edge.wider > 0)
                throw new Error(`Servers is ${edge.wider} px past the edge at ${width} px: ${edge.what}`);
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
            await shoot(page, `fleet-database-paths-s2-${locale ?? "en"}`);
            await shoot(page, `fleet-database-paths-s3-mesh-${locale ?? "en"}`);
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

      await databaseSurfaces(page, run, cli, primary.id, second.id, appServer);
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

async function databaseSurfaces(
  page: Page,
  { origin, step, shoot }: FlowRun,
  cli: (...args: string[]) => string,
  appServerId: string,
  dbServerId: string,
  appServer: string,
) {
  const appName = "analytics-reader";
  const clickHouse = "svc_paths_clickhouse";
  const mongo = "svc_paths_mongo";
  const dbServer = "vps-2";
  const wire = (...fields: Buffer[]) => Buffer.concat(fields);
  cli("services", "create", appName, "--project", "default", "--on", appServerId, "--app-image", "nginx:1.28", "--yes");
  const routes: RegExp[] = [];
  const respond = async (rpc: string, body: Buffer) => {
    const path = new RegExp(`/dockwell\\.v1\\.${rpc.replace(".", "/")}(\\?|$)`);
    await page.route(path, (route) => route.fulfill({ status: 200, contentType: "application/proto", body }));
    routes.push(path);
  };
  try {
    const { services } = JSON.parse(cli("services", "list", "--json")) as {
      services: { id: string; resource: { name: string; scope: string } }[];
    };
    const app = services.find((s) => s.resource.name === appName);
    if (!app) throw new Error("the analytics reader isn't listed");
    const db = (id: string, name: string, engine: number, image: string, port: number, flags: Buffer) =>
      wire(
        bytes(1, id),
        bytes(2, wire(bytes(1, "service"), bytes(2, app.resource.scope), bytes(3, name))),
        number(3, engine),
        bytes(4, image),
        number(9, port),
        bytes(10, name),
        bytes(12, wire(bytes(1, dbServerId), bytes(2, dbServer), bytes(5, image.split(":").at(-1) ?? ""), flags)),
        ...(engine === 7 ? [number(18, 8123)] : []),
      );
    const analytics = db(clickHouse, "warehouse", 7, "clickhouse:26.3", 9000, number(21, 1));
    const documents = db(mongo, "documents", 6, "mongo:8.0", 27017, bytes(17, "rs0"));
    await respond("DatabaseService.ListDatabases", wire(bytes(1, analytics), bytes(1, documents)));
    await respond("DatabaseService.GetDatabase", bytes(1, analytics));
    await respond(
      "DatabaseService.ListLinkReach",
      bytes(
        1,
        wire(
          bytes(1, appName),
          bytes(2, app.resource.scope),
          bytes(3, "production"),
          bytes(5, "default"),
          bytes(6, "warehouse"),
          bytes(
            7,
            wire(
              bytes(1, appServerId),
              bytes(2, appServer),
              bytes(3, dbServerId),
              bytes(4, dbServer),
              number(6, 2),
              number(681, 7),
              number(682, 8123),
              number(682, 9000),
            ),
          ),
        ),
      ),
    );
    const need = wire(bytes(1, "database"), bytes(2, "Database"), bytes(3, number(1, 7)));
    const entry = wire(bytes(1, "path-analytics"), bytes(2, "Path analytics"), bytes(5, "1"), bytes(40, need));
    const fresh = wire(bytes(1, "database"), bytes(2, "new:clickhouse"), number(3, 7), bytes(4, "26.3"));
    const shared = wire(
      bytes(1, "database"),
      bytes(2, "service:data/production/warehouse"),
      number(3, 7),
      bytes(4, "26.3"),
      bytes(7, "data"),
      bytes(8, "production"),
      bytes(9, "warehouse"),
      bytes(10, clickHouse),
      bytes(13, dbServer),
      number(46, 1),
      bytes(
        680,
        wire(bytes(1, appServerId), bytes(2, appServer), bytes(3, dbServerId), bytes(4, dbServer), number(5, 1200)),
      ),
      number(681, 8123),
      number(681, 9000),
    );
    const unverified = wire(
      bytes(1, "database"),
      bytes(2, "service:data/production/unverified-clickhouse"),
      number(3, 7),
      bytes(4, "26.3"),
      bytes(7, "data"),
      bytes(8, "production"),
      bytes(9, "unverified-clickhouse"),
      bytes(10, "svc_paths_unverified_clickhouse"),
      bytes(11, "Dockwell hasn't verified that the ClickHouse administrator requires a password"),
      bytes(13, dbServer),
      number(46, 1),
      number(47, 5),
    );
    await respond(
      "CatalogService.GetCatalogEntry",
      wire(bytes(1, entry), bytes(2, "path-analytics"), bytes(80, fresh), bytes(80, shared), bytes(80, unverified)),
    );

    for (const locale of [null, "zh-CN"] as const) {
      const lang = locale ?? "en";
      await setLocale(page, locale);
      step(`database paths: the install picker keeps the server link outside the label in ${lang}`);
      await page.goto(`${origin}/catalog/path-analytics/install`);
      await page.getByRole("button", { name: /Change database|更改 database/i }).click();
      const picker = onTop(page.getByRole("dialog"));
      const choice = picker.locator(".catalog-need-card", { hasText: "warehouse" });
      await choice.getByText(/TCP 8123, 9000/).waitFor();
      const server = choice.getByRole("link", { name: dbServer, exact: true });
      if (
        (await server.getAttribute("href")) !== `/servers/${dbServerId}` ||
        (await choice.locator("label a").count()) > 0
      )
        throw new Error("the database picker's server link must be outside its radio label");
      await shoot(page, `fleet-database-paths-s2-picker-${lang}`);
      const password = picker
        .locator(".catalog-need-card", { hasText: "unverified-clickhouse" })
        .getByRole("button", { name: /Set a password|设置密码/ });
      await password.scrollIntoViewIfNeeded();
      await shoot(page, `fleet-database-paths-s2-password-${lang}`);

      step(`database paths: Connect shows both ClickHouse ports and refuses MongoDB discovery in ${lang}`);
      await page.goto(`${origin}/apps/${app.id}/environment`);
      await page.getByRole("button", { name: /Connect a database|连接数据库|连接一个数据库/ }).click();
      const connect = onTop(page.getByRole("dialog"));
      const select = connect.getByRole("combobox", { name: /Database server|数据库服务器/ });
      await select.selectOption(clickHouse);
      await connect.getByText(/HTTP port 8123.*Native port 9000|HTTP 端口 8123.*原生协议端口 9000/).waitFor();
      if (
        (await connect.getByRole("link", { name: dbServer, exact: true }).getAttribute("href")) !==
        `/servers/${dbServerId}`
      )
        throw new Error("Connect did not link to the database's server");
      await shoot(page, `fleet-database-paths-s2-connect-${lang}`);
      await select.selectOption(mongo);
      await connect.getByText(/MongoDB uses a replica set|MongoDB 使用副本集/).waitFor();
      await shoot(page, `fleet-database-paths-s2-mongo-${lang}`);

      step(`database paths: the database overview names the path problem and its action in ${lang}`);
      await page.goto(`${origin}/databases/${clickHouse}`);
      const linked = page.getByRole("region", { name: /Apps on other servers|其他服务器上的应用/ });
      await linked.getByText(/TCP 8123, 9000/).waitFor();
      await linked.getByRole("link", { name: /Open private network|打开私有网络/ }).waitFor();
      await shoot(page, `fleet-database-paths-s2-overview-${lang}`);

      await sliceFour(
        page,
        { origin, step, shoot },
        lang,
        app,
        appServerId,
        dbServerId,
        appServer,
        dbServer,
        clickHouse,
      );
    }

    const caches = [
      {
        engine: 4,
        label: "Redis",
        id: "svc_paths_redis",
        name: "shared-redis",
        image: "redis:8.10",
        port: 6379,
        delay: 800,
      },
      {
        engine: 5,
        label: "Valkey",
        id: "svc_paths_valkey",
        name: "shared-valkey",
        image: "valkey/valkey:9.2",
        port: 6380,
        delay: 1800,
      },
    ] as const;
    const cacheNeed = wire(bytes(1, "cache"), bytes(2, "Cache"), ...caches.map((c) => bytes(3, number(1, c.engine))));
    const cacheEntry = wire(bytes(1, "path-cache"), bytes(2, "Path cache"), bytes(5, "1"), bytes(40, cacheNeed));
    const cacheOpts = caches.map((c) =>
      bytes(
        80,
        wire(
          bytes(1, "cache"),
          bytes(2, `service:data/production/${c.name}`),
          number(3, c.engine),
          bytes(4, c.image.split(":").at(-1) ?? ""),
          bytes(7, "data"),
          bytes(8, "production"),
          bytes(9, c.name),
          bytes(10, c.id),
          bytes(13, dbServer),
          number(40, 1),
          number(46, 1),
          number(681, c.port),
          bytes(
            680,
            wire(
              bytes(1, appServerId),
              bytes(2, appServer),
              bytes(3, dbServerId),
              bytes(4, dbServer),
              number(5, c.delay),
            ),
          ),
        ),
      ),
    );
    const newCache = bytes(80, wire(bytes(1, "cache"), bytes(2, "new:redis"), number(3, 4), bytes(4, "8.10")));
    const blockedCache = (name: string, block: number) =>
      bytes(
        80,
        wire(
          bytes(1, "cache"),
          bytes(2, `service:data/production/${name}`),
          number(3, 4),
          bytes(4, "8.10"),
          bytes(7, "data"),
          bytes(8, "production"),
          bytes(9, name),
          bytes(10, `svc_paths_${name}`),
          bytes(13, dbServer),
          number(46, 1),
          number(47, block),
          bytes(
            680,
            wire(
              bytes(1, appServerId),
              bytes(2, appServer),
              bytes(3, dbServerId),
              bytes(4, dbServer),
              number(8, block),
            ),
          ),
        ),
      );
    await respond(
      "CatalogService.GetCatalogEntry",
      wire(
        bytes(1, cacheEntry),
        bytes(2, "path-cache"),
        newCache,
        ...cacheOpts,
        blockedCache("cluster-cache", 28),
        blockedCache("unscoped-cache", 29),
        blockedCache("old-agent-cache", 30),
      ),
    );
    const reader = wire(
      bytes(1, "svc_cache_reader"),
      bytes(2, wire(bytes(1, "service"), bytes(2, app.resource.scope), bytes(3, "cache-reader"))),
      number(3, 2),
    );
    await respond(
      "CatalogService.InstallCatalogEntry",
      bytes(
        1,
        wire(
          bytes(1, "chg_cache_path"),
          bytes(2, "Install Path cache"),
          number(3, 1),
          bytes(
            7,
            wire(
              bytes(1, "path-cache"),
              bytes(2, number(1, 1)),
              bytes(3, reader),
              bytes(4, wire(bytes(1, appServerId), bytes(2, appServer), bytes(6, reader))),
              bytes(8, bytes(1, "cache_link_password")),
              bytes(
                8,
                wire(
                  bytes(1, "catalog_need_server"),
                  bytes(2, "cache runs on vps-2 alone"),
                  ...["cache", dbServer, "Path cache", appServer, "load", String(3_435_973_837), "40", "55"].map((n) =>
                    bytes(4, n),
                  ),
                ),
              ),
            ),
          ),
        ),
      ),
    );
    const watch = /\/dockwell\.v1\.ServerService\/WatchServers(\?|$)/;
    const version = /\/dockwell\.v1\.SystemService\/GetVersion(\?|$)/;
    let released = true;
    const frame = (payload: Buffer, flag = 0) => {
      const header = Buffer.alloc(5);
      header[0] = flag;
      header.writeUInt32BE(payload.length, 1);
      return wire(header, payload);
    };
    const observed = (id: string, name: string, agentVersion: string) =>
      frame(bytes(1, wire(bytes(1, id), bytes(2, name), number(4, 1), bytes(9, bytes(1, agentVersion)))));
    await page.route(watch, (route) =>
      route.fulfill({
        contentType: "application/connect+proto",
        body: wire(
          observed(appServerId, appServer, "v0.46.0"),
          observed(dbServerId, dbServer, "v0.45.0"),
          frame(number(3, 1)),
          frame(Buffer.from("{}"), 2),
        ),
      }),
    );
    await page.route(version, (route) =>
      route.fulfill({
        contentType: "application/proto",
        body: bytes(1, bytes(1, released ? "v0.46.0" : "devel")),
      }),
    );
    routes.push(watch, version);
    await respond("DatabaseService.ListDatabaseReplicas", wire(number(3, 1), number(4, 1)));
    let shown: (typeof caches)[number] = caches[0];
    const cacheDB = /\/dockwell\.v1\.DatabaseService\/GetDatabase(\?|$)/;
    const cacheReach = /\/dockwell\.v1\.DatabaseService\/ListLinkReach(\?|$)/;
    for (const path of [cacheDB, cacheReach]) {
      await page.unroute(path);
      routes.push(path);
    }
    await page.route(cacheDB, (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/proto",
        body: bytes(1, db(shown.id, shown.name, shown.engine, shown.image, shown.port, Buffer.alloc(0))),
      }),
    );
    await page.route(cacheReach, (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/proto",
        body: bytes(
          1,
          wire(
            bytes(1, appName),
            bytes(2, app.resource.scope),
            bytes(3, "production"),
            bytes(5, "default"),
            bytes(6, "cache"),
            bytes(
              7,
              wire(
                bytes(1, appServerId),
                bytes(2, appServer),
                bytes(3, dbServerId),
                bytes(4, dbServer),
                number(5, shown.delay),
                number(681, shown.engine),
                number(682, shown.port),
              ),
            ),
          ),
        ),
      }),
    );
    await respond(
      "ServiceService.GetServicePlacement",
      wire(
        bytes(1, app.id),
        bytes(2, appName),
        bytes(4, wire(bytes(1, appServerId), bytes(2, appServer), number(3, 1), number(4, 1), number(6, 1))),
        bytes(4, wire(bytes(1, dbServerId), bytes(2, dbServer), number(6, 1))),
        number(600, 1),
      ),
    );
    await respond(
      "ServiceService.RelocateService",
      bytes(
        1,
        wire(
          bytes(1, "chg_move_cache"),
          bytes(2, "Move cache to vps-2"),
          number(3, 1),
          bytes(
            7,
            wire(
              bytes(1, "cache-move"),
              bytes(2, number(2, 1)),
              bytes(
                3,
                wire(
                  bytes(1, app.id),
                  bytes(2, wire(bytes(1, "service"), bytes(2, app.resource.scope), bytes(3, appName))),
                  number(3, 3),
                  number(4, 1),
                  bytes(6, dbServerId),
                  bytes(7, appServerId),
                ),
              ),
              bytes(8, wire(bytes(1, "fleet_move_cache_accounts"), bytes(4, "blog"), bytes(4, "worker"))),
              bytes(8, bytes(1, "cache_link_password")),
            ),
          ),
        ),
      ),
    );
    step("database paths: the volume move names both users and keeps their passwords");
    await setLocale(page, null);
    await page.goto(`${origin}/apps/${app.id}`);
    const replicas = page.getByRole("region", { name: "Replicas" });
    await replicas.getByRole("button", { name: "Move", exact: true }).click();
    await replicas.getByRole("combobox", { name: "Destination server" }).selectOption(dbServerId);
    await replicas.getByRole("button", { name: "Review move" }).click();
    const move = onTop(page.getByRole("dialog"));
    await move.getByText("Move cache users blog and worker and keep their passwords").waitFor();
    await move.getByText(/cache password crosses each server's bridge in clear text/).waitFor();
    await shoot(page, "fleet-database-paths-cache-move");
    await page.keyboard.press("Escape");
    for (const locale of [null, "zh-CN"] as const) {
      const lang = locale ?? "en";
      await setLocale(page, locale);
      const cachePicker = async () => {
        await page.goto(`${origin}/catalog/path-cache/install`);
        const place = page.getByRole("group", { name: /Runs on|运行于/ });
        const change = place.getByRole("button", { name: /Change where it runs|更改运行位置/ });
        await change.or(place.getByRole("checkbox", { name: new RegExp(appServer) })).waitFor();
        if (await change.isVisible()) await change.click();
        await place.getByRole("checkbox", { name: new RegExp(appServer) }).check();
        await place.getByRole("checkbox", { name: new RegExp(dbServer) }).uncheck();
        await page.getByRole("button", { name: /Change cache|更改 cache/i }).click();
        return onTop(page.getByRole("dialog"));
      };
      step(`database paths: the cache picker shows Redis and Valkey's ports in ${lang}`);
      released = true;
      const picker = await cachePicker();
      for (const c of caches) {
        const choice = picker.locator(".catalog-need-card", { hasText: c.name });
        await choice.getByText(new RegExp(`${c.label}.*TCP ${c.port}`)).waitFor();
        if ((await choice.locator("label a").count()) > 0)
          throw new Error("a cache's server link is inside its radio label");
      }
      await shoot(page, `fleet-database-paths-s3-picker-${lang}`);
      const runBeside = picker.locator(".catalog-need-card", { hasText: "unscoped-cache" }).getByRole("button", {
        name: /Run on vps-2|在 vps-2 上运行/,
      });
      const upgrade = picker.locator(".catalog-need-card", { hasText: "old-agent-cache" }).getByRole("link", {
        name: /Upgrade agent|升级代理/,
      });
      await picker
        .locator(".catalog-need-card", { hasText: "cluster-cache" })
        .getByRole("button", {
          name: /Run on vps-2|在 vps-2 上运行/,
        })
        .waitFor();
      await runBeside.waitFor();
      await upgrade.scrollIntoViewIfNeeded();
      if (!(await upgrade.getAttribute("href"))?.includes(`servers=${dbServerId}&action=upgrade`)) {
        throw new Error("the cache refusal did not link to the agent upgrade for vps-2");
      }
      await shoot(page, `fleet-database-paths-s3-blocked-${lang}`, upgrade);
      await runBeside.click();
      await runBeside.waitFor({ state: "hidden" });
      if (locale === null) {
        await cachePicker();
        await upgrade.click();
        await page.waitForURL(
          (url) => url.pathname === "/fleet-actions" && url.searchParams.get("servers") === dbServerId,
        );
      }
      released = false;
      const fallback = await cachePicker();
      const updates = fallback.locator(".catalog-need-card", { hasText: "old-agent-cache" }).getByRole("link", {
        name: /Server updates|服务器更新/,
      });
      await updates.scrollIntoViewIfNeeded();
      if ((await updates.getAttribute("href")) !== `/servers/${dbServerId}/updates`) {
        throw new Error("the cache refusal did not link to server updates when no upgrade was available");
      }
      await shoot(page, `fleet-database-paths-s3-updates-${lang}`, updates);
      if (locale === null) {
        await updates.click();
        await page.waitForURL((url) => url.pathname === `/servers/${dbServerId}/updates`);
        await cachePicker();
      }
      const redis = fallback.locator(".catalog-need-card", { hasText: "shared-redis" });
      await redis.getByRole("radio").check();
      const request = page.waitForRequest((r) => r.url().endsWith(".CatalogService/InstallCatalogEntry"));
      await page.getByRole("button", { name: /Review plan|审查计划/ }).click();
      const body = (await request).postDataBuffer();
      if (!body?.includes(appServerId) || !body.includes("service:data/production/shared-redis")) {
        throw new Error("the install did not choose Redis on another server");
      }
      step(`database paths: the install plan discloses clear-text cache authentication in ${lang}`);
      await onTop(page.getByRole("dialog"))
        .getByText(/cache password crosses each server's bridge in clear text|缓存密码在两台服务器的网桥上以明文传输/)
        .waitFor();
      await shoot(page, `fleet-database-paths-s3-plan-${lang}`);
      for (const c of caches) {
        shown = c;
        step(`database paths: the ${c.label} overview shows the reader and port in ${lang}`);
        await page.goto(`${origin}/databases/${c.id}`);
        const linked = page.getByRole("region", { name: /Apps on other servers|其他服务器上的应用/ });
        await linked.getByText(new RegExp(`${c.label}.*TCP ${c.port}`)).waitFor();
        await linked.getByRole("link", { name: appServer, exact: true }).waitFor();
        await shoot(page, `fleet-database-paths-s3-${c.label.toLowerCase()}-${lang}`);
      }
      // ADR 0134's slice 4: a new cache beside an app placed on both servers, which the stream above has
      // connected, runs on one of them, which the install sheet's Advanced picks.
      step(`database paths: a new database beside an app on both servers runs where Advanced picks, in ${lang}`);
      await page.goto(`${origin}/catalog/path-cache/install`);
      const place = page.getByRole("group", { name: /Runs on|运行于/ });
      const change = place.getByRole("button", { name: /Change where it runs|更改运行位置/ });
      await change.or(place.getByRole("checkbox", { name: new RegExp(appServer) })).waitFor();
      if (await change.isVisible()) await change.click();
      await place.getByRole("checkbox", { name: new RegExp(appServer) }).check();
      await place.getByRole("checkbox", { name: new RegExp(dbServer) }).check();
      await page.getByRole("button", { name: /^(Advanced|高级)/ }).click();
      const where = page.getByRole("combobox", { name: /Where cache runs|cache 的运行位置/ });
      await where.waitFor();
      await where.selectOption(dbServerId);
      await where.scrollIntoViewIfNeeded();
      const asked = page.waitForRequest((r) => r.url().endsWith(".CatalogService/InstallCatalogEntry"));
      await shoot(page, `fleet-database-paths-s4-where-${lang}`, where);
      await page.getByRole("button", { name: /Review plan|审查计划/ }).click();
      const planned = (await asked).postDataBuffer();
      if (!planned?.includes(bytes(681, wire(bytes(1, "cache"), bytes(2, dbServerId))))) {
        throw new Error("the install didn't ask for the cache on vps-2");
      }
      step(`database paths: the install plan says where the new cache runs, and why, in ${lang}`);
      const note = onTop(page.getByRole("dialog")).getByText(
        /cache runs on vps-2 alone: the most free memory|cache 只运行在 vps-2 上/,
      );
      await note.waitFor();
      await shoot(page, `fleet-database-paths-s4-note-${lang}`, note);
    }
  } finally {
    await setLocale(page, null);
    for (const path of routes) await page.unroute(path);
    cli("services", "delete", appName, "--project", "default", "--yes");
  }
}

/** A field of a double. */
function double(field: number, value: number): Buffer {
  const b = Buffer.alloc(9);
  b[0] = (field << 3) | 1;
  b.writeDoubleLE(value, 1);
  return b;
}

/**
 * ADR 0134's slice 4: fleet ingress holds the reader's replica on the app's server out of traffic while its
 * path to the database fails, which the traffic path says with the problem and its fix.
 */
async function sliceFour(
  page: Page,
  { origin, step, shoot }: Pick<FlowRun, "origin" | "step" | "shoot">,
  lang: string,
  app: { id: string; resource: { name: string; scope: string } },
  appServerId: string,
  dbServerId: string,
  appServer: string,
  dbServer: string,
  databaseId: string,
) {
  const domain = "reader.example.com";
  const wire = (...fields: Buffer[]) => Buffer.concat(fields);
  const name = app.resource.name;
  const fleetDomain = wire(
    bytes(1, domain),
    bytes(2, app.resource.scope),
    bytes(3, `https://${domain}`),
    bytes(4, wire(bytes(1, "rte_paths_reader"), bytes(2, "reader"), bytes(4, name), number(5, 80))),
    bytes(5, wire(bytes(1, appServerId), bytes(2, appServer))),
    bytes(5, wire(bytes(1, dbServerId), bytes(2, dbServer))),
    number(560, 1),
  );
  // The reader on the app's server can't reach warehouse on vps-2 and is held out; the one beside it takes
  // every request.
  // Held out while the other replica reaches it; kept, where both fail, as the database refuses its port.
  let allFail = false;
  const hold = () =>
    allFail
      ? wire(
          bytes(1, "database"),
          bytes(2, "warehouse"),
          bytes(3, databaseId),
          bytes(4, dbServerId),
          bytes(5, dbServer),
          number(6, 3),
          number(7, 8123),
        )
      : wire(
          bytes(1, "database"),
          bytes(2, "warehouse"),
          bytes(3, databaseId),
          bytes(4, dbServerId),
          bytes(5, dbServer),
          number(6, 2),
          number(7, 8123),
          number(9, 1),
        );
  const replica = (serverId: string, serverName: string, share: number, held: boolean) =>
    bytes(
      5,
      wire(
        bytes(1, name),
        bytes(2, serverId),
        bytes(3, serverName),
        number(5, 4),
        ...(share ? [double(7, share)] : []),
        number(8, 1),
        ...(held ? [bytes(681, hold())] : []),
      ),
    );
  const ingress = (serverId: string, serverName: string) =>
    bytes(3, wire(bytes(1, serverId), bytes(2, serverName), number(4, 1), double(6, 0.5)));
  const path = () =>
    wire(
      bytes(1, domain),
      ingress(appServerId, appServer),
      ingress(dbServerId, dbServer),
      bytes(4, wire(bytes(2, name), bytes(3, app.id), bytes(4, "production"), bytes(5, "default"))),
      replica(appServerId, appServer, allFail ? 0.5 : 0, true),
      replica(dbServerId, dbServer, allFail ? 0.5 : 1, allFail),
      number(6, 1),
      number(7, 1),
      number(8, 2),
      number(9, 30),
    );
  const answer = (body: Buffer) => (route: { fulfill: (r: object) => Promise<void> }) =>
    route.fulfill({ status: 200, contentType: "application/proto", body });
  const listDomains = /\/dockwell\.v1\.DomainService\/ListDomains(\?|$)/;
  const traffic = /\/dockwell\.v1\.DomainService\/GetTrafficPath(\?|$)/;
  const listTraffic = /\/dockwell\.v1\.DomainService\/ListTrafficPaths(\?|$)/;
  // Both servers connected, as the fleet would have them: the replica beside the database takes the requests.
  const watch = /\/dockwell\.v1\.ServerService\/WatchServers(\?|$)/;
  const frame = (payload: Buffer, flag = 0) => {
    const header = Buffer.alloc(5);
    header[0] = flag;
    header.writeUInt32BE(payload.length, 1);
    return wire(header, payload);
  };
  const connected = (id: string, serverName: string) =>
    frame(bytes(1, wire(bytes(1, id), bytes(2, serverName), number(4, 1))));
  await page.route(watch, (route) =>
    route.fulfill({
      contentType: "application/connect+proto",
      body: wire(
        connected(appServerId, appServer),
        connected(dbServerId, dbServer),
        frame(number(3, 1)),
        frame(Buffer.from("{}"), 2),
      ),
    }),
  );
  await page.route(listDomains, answer(bytes(1, fleetDomain)));
  await page.route(traffic, (route) => answer(bytes(1, path()))(route));
  await page.route(listTraffic, (route) => answer(bytes(1, path()))(route));
  // The app runs on both servers.
  const placement = /\/dockwell\.v1\.ServiceService\/GetServicePlacement(\?|$)/;
  const placed = (serverId: string, serverName: string) =>
    bytes(
      4,
      wire(
        bytes(1, serverId),
        bytes(2, serverName),
        number(3, 1),
        number(4, 1),
        number(6, 1),
        bytes(8, "runs_already"),
      ),
    );
  await page.route(
    placement,
    answer(
      wire(
        bytes(1, app.id),
        bytes(2, name),
        placed(appServerId, appServer),
        placed(dbServerId, dbServer),
        number(8, 2),
      ),
    ),
  );
  try {
    step(`database paths: the traffic path holds out a replica whose link fails, with why and its fix, in ${lang}`);
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/domains`);
    const row = page.getByRole("row", { name: new RegExp(domain.replaceAll(".", "\\.")) });
    await row.getByRole("button", { name: /Traffic path|流量路径/ }).click();
    const sheet = onTop(page.getByRole("dialog", { name: /Traffic path|流量路径/ }));
    await sheet.getByText(/Held out · can't reach warehouse|未接入流量 · 无法连接 warehouse/).waitFor();
    await sheet
      .getByText(
        new RegExp(`${appServer} has no working path to ${dbServer}|${appServer} 到 ${dbServer} 没有可用的路径`),
      )
      .waitFor();
    await sheet.getByRole("link", { name: /Open private network|打开私有网络/ }).waitFor();
    await sheet.getByText(/1 of 2 taking traffic|2 个中有 1 个正在接收流量/).waitFor();
    await shoot(page, `fleet-database-paths-s4-held-${lang}`);
    await page.keyboard.press("Escape");

    step(`database paths: the app page's replicas hold one out, and keep both where both fail, in ${lang}`);
    await page.goto(`${origin}/apps/${app.id}`);
    const replicas = page.getByRole("region", { name: /^(Replicas|副本)$/ });
    await replicas.getByText(/Held out · can't reach warehouse|未接入流量 · 无法连接 warehouse/).waitFor();
    await replicas.getByRole("link", { name: /Open private network|打开私有网络/ }).waitFor();
    await replicas.scrollIntoViewIfNeeded();
    await shoot(page, `fleet-database-paths-s4-app-${lang}`, replicas);
    allFail = true;
    await page.reload();
    await replicas
      .getByText(/Kept · no replica reaches warehouse|仍接入流量 · 没有副本能连接 warehouse/)
      .first()
      .waitFor();
    await replicas.scrollIntoViewIfNeeded();
    await shoot(page, `fleet-database-paths-s4-kept-${lang}`, replicas);
  } finally {
    await page.unroute(listDomains);
    await page.unroute(traffic);
    await page.unroute(listTraffic);
    await page.unroute(watch);
    await page.unroute(placement);
  }
}
