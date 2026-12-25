// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { clone, create } from "@bufbuild/protobuf";
import {
  CatalogConnectionBlock,
  CatalogDatabaseBlock,
  CatalogNeedOptionSchema,
  CatalogNeedReachSchema,
  CatalogSourceInfoSchema,
  ChangeSchema,
  ChangeState,
  CloudflareName,
  Connection,
  ConnectionInfoSchema,
  ConnectionReach,
  Engine,
  EntrySchema,
  Feature,
  InputType,
  type InstallCatalogEntryRequest,
  Kind,
  LinkKind,
  NeedSchema,
  NeedSetSchema,
  Part,
  PlanAction,
  type ProposeChangeRequest,
  Role,
  RouteWay,
  TranslationSchema,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { expectAccessible } from "../../test/a11y";
import { authState, mira } from "../../test/auth";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { keepsApart } from "./needs";

// WordPress as ADR 0084 has it: its database a need its own MariaDB meets, or a
// new MySQL from the catalog in its place.
const wordpress = create(EntrySchema, {
  id: "wordpress",
  name: "WordPress",
  summary: "Websites and blogs, with themes and plugins",
  category: "cms",
  version: "7.1.3",
  appLicense: "GPL-2.0-or-later",
  web: { service: "wordpress" },
  databases: ["db"],
  inputs: [
    { name: "PORT", label: "Port on this server", type: InputType.PORT, defaultValue: "8085" },
    { name: "MARIADB_ROOT_PASSWORD", label: "Database root password", type: InputType.SECRET, generate: 32 },
  ],
  needs: [
    create(NeedSchema, {
      name: "db",
      label: "Database",
      service: "db",
      database: "wordpress",
      user: "wordpress",
      accepts: [
        { engine: Engine.MYSQL, versions: ">=8.0" },
        { engine: Engine.MARIADB, versions: ">=10.6" },
      ],
      sets: [
        { name: "DB_ADDRESS", part: Part.ADDRESS },
        { name: "MARIADB_PASSWORD", part: Part.PASSWORD },
      ],
    }),
  ],
});

const ownMariaDB = create(CatalogNeedOptionSchema, {
  need: "db",
  choice: "new:mariadb",
  engine: Engine.MARIADB,
  version: "12.3.3",
});
const catalogMySQL = create(CatalogNeedOptionSchema, {
  need: "db",
  choice: "new:mysql",
  engine: Engine.MYSQL,
  version: "8.4.11",
  entry: "mysql",
  entryName: "MySQL",
});

function api(needs = [ownMariaDB, catalogMySQL], more: Api["catalog"] = {}): Api {
  const watch = feed<WatchServersResponse>();
  watch.push(changed(aServer({ id: "srv_1", name: "hz-1" })), snapshotComplete);
  return {
    servers: { watchServers: watch.stream },
    containers: { listContainers: () => ({ containers: [] }) },
    catalog: {
      listCatalogEntries: () => ({ entries: [wordpress] }),
      getCatalogEntry: () => ({
        entry: wordpress,
        project: "wordpress",
        values: { PORT: "8085" },
        parts: [
          { service: "wordpress", image: "wordpress:7.1.3-apache", opens: true },
          { service: "db", image: "mariadb:12.3.3", database: true, volumes: ["data"] },
        ],
        needs,
      }),
      ...more,
    },
  };
}

it("uses the catalog's Chinese summary and Dockwell's translated port label in the install sheet", async () => {
  const entry = clone(EntrySchema, wordpress);
  entry.translations["zh-CN"] = create(TranslationSchema, { summary: "使用主题和插件搭建网站与博客" });
  for (const input of entry.inputs) {
    if (input.type === InputType.PORT) input.labelKey = "port_on_server";
  }
  await activateLocale("zh-CN");
  try {
    renderAt(
      "/catalog/wordpress/install",
      api(undefined, { getCatalogEntry: () => ({ entry, project: "wordpress", values: { PORT: "8085" } }) }),
    );
    const sheet = await screen.findByRole("dialog", { name: "安装 WordPress" });
    expect(await within(sheet).findByText("使用主题和插件搭建网站与博客")).toBeVisible();
    expect(await within(sheet).findByText("此服务器上的端口")).toBeVisible();
  } finally {
    await activateLocale("en");
  }
});

describe("An app's needs as it's installed", () => {
  it("meets each with a new one beside the app by default, a line with Change, and plans it", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    const { container } = renderAt(
      "/catalog/wordpress/install",
      api(undefined, {
        installCatalogEntry: (req) => {
          asked = req;
          return { change };
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Database" });
    expect(row).toHaveTextContent("New MariaDB 12.3.3 beside WordPress");
    expect(within(row).getByRole("button", { name: "Change database" })).toBeVisible();
    await expectAccessible(container);
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.needs).toEqual({ db: "new:mariadb" });
  });

  // On several servers, a new database runs on one of them: the one with the most free memory unless someone
  // picks another under Advanced, which goes in the plan's request (ADR 0134).
  it("runs a new database on one of the app's servers, picked under Advanced", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_1", name: "hz-1" })),
      changed(aServer({ id: "srv_2", name: "hz-2" })),
      snapshotComplete,
    );
    renderAt("/catalog/wordpress/install", {
      ...api(undefined, {
        installCatalogEntry: (req) => {
          asked = req;
          return { change };
        },
      }),
      servers: { watchServers: watch.stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /Install WordPress/ });
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    const changeWhere = within(runsOn).queryByRole("button", { name: "Change where it runs" });
    if (changeWhere) await user.click(changeWhere);
    for (const name of [/hz-1/, /hz-2/]) {
      const box = within(runsOn).getByRole("checkbox", { name });
      if (!(box as HTMLInputElement).checked) await user.click(box);
    }
    await user.click(within(sheet).getByRole("button", { name: /^Advanced/ }));
    const where = await within(sheet).findByRole("combobox", { name: "Where database runs" });
    expect(where).toHaveValue("");
    expect(within(where).getByRole("option", { name: "The server with the most free memory" })).toBeInTheDocument();
    expect(where).toHaveAccessibleDescription("WordPress on its other servers reaches it by its private name.");
    await user.selectOptions(where, "srv_2");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.needServers).toEqual({ db: "srv_2" });
    expect([...(asked?.servers ?? [])].sort()).toEqual(["srv_1", "srv_2"]);
  });

  it("picks another engine the app takes, with what it takes beneath, in the plan and its CLI command", async () => {
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    const { container } = renderAt(
      "/catalog/wordpress/install",
      api(undefined, {
        installCatalogEntry: (req) => {
          asked = req;
          return { change };
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    await user.click(await within(sheet).findByRole("button", { name: "Change database" }));
    const picker = within(sheet).getByRole("group", { name: "Database" });
    expect(within(picker).getByRole("radio", { name: "New MariaDB 12.3.3" })).toBeChecked();
    expect(picker).toHaveTextContent("MySQL ≥8.0 · MariaDB ≥10.6");
    await user.click(within(picker).getByRole("radio", { name: "New MySQL 8.4.11" }));
    await expectAccessible(container);
    await user.click(within(sheet).getByRole("button", { name: "Advanced" }));
    await user.click(within(sheet).getByRole("button", { name: "Copy as CLI command" }));
    expect(writeText).toHaveBeenLastCalledWith("dockwell catalog install wordpress --needs db=new:mysql");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.needs).toEqual({ db: "new:mysql" });
  });

  it("offers no choice where there's one way, and asks nothing of it", async () => {
    renderAt("/catalog/wordpress/install", api([ownMariaDB]));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Database" });
    expect(row).toHaveTextContent("New MariaDB 12.3.3 beside WordPress");
    expect(within(row).queryByRole("button")).not.toBeInTheDocument();
  });

  it("waits, and says so, where nothing here can make what the app needs, with where the catalog has one", async () => {
    const mysql = create(EntrySchema, {
      id: "mysql",
      name: "MySQL",
      summary: "Relational database",
      category: "databases",
    });
    renderAt("/catalog/wordpress/install", api([], { listCatalogEntries: () => ({ entries: [wordpress, mysql] }) }));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Database" });
    expect(row).toHaveTextContent("Nothing here can make one yet");
    expect(within(sheet).getByText("Nothing here can make its database yet")).toBeVisible();
    expect(within(sheet).getByRole("button", { name: /Review plan/ })).toBeDisabled();
    // The catalog has MySQL, which the app takes, and no MariaDB.
    const link = await within(row).findByRole("link", { name: "MySQL in the catalog" });
    expect(link).toHaveAttribute("href", "/catalog/mysql");
    expect(within(row).queryByRole("link", { name: "MariaDB in the catalog" })).toBeNull();
  });

  it("says a new one with no version without a gap where the version would be", async () => {
    const unversioned = create(CatalogNeedOptionSchema, { need: "db", choice: "new:mariadb", engine: Engine.MARIADB });
    renderAt("/catalog/wordpress/install", api([unversioned]));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Database" });
    expect(row.textContent).toContain("New MariaDB beside WordPress");
    expect(row.textContent).not.toMatch(/MariaDB {2}beside/);
  });

  it("keeps its picker to the sheet's width on a phone", async () => {
    onPhone();
    const user = userEvent.setup();
    renderAt("/catalog/wordpress/install", api());
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    await user.click(await within(sheet).findByRole("button", { name: "Change database" }));
    const picker = within(sheet).getByRole("group", { name: "Database" });
    expect(within(picker).getAllByRole("radio")).toHaveLength(2);
    expect(picker.closest(".catalog-sheet")).toHaveClass("is-phone");
  });
});

const sharedDB = create(CatalogNeedOptionSchema, {
  need: "db",
  choice: "service:data/production/db",
  engine: Engine.MARIADB,
  version: "11.4.4",
  project: "data",
  environment: "production",
  service: "db",
  serviceId: "svc_db",
  sharedWith: ["shop"],
});
const administered = create(CatalogNeedOptionSchema, {
  need: "db",
  choice: "service:cloud/production/db",
  engine: Engine.MARIADB,
  version: "11.4.4",
  project: "cloud",
  environment: "production",
  service: "db",
  why: "nextcloud signs in to it as its administrator",
  databaseBlock: CatalogDatabaseBlock.EXTERNAL_ADMINISTRATOR,
  blockingApp: "nextcloud",
});
const storeDatabase = create(CatalogNeedOptionSchema, {
  ...sharedDB,
  choice: "service:store-db/production/db",
  project: "store-db",
  serviceId: "svc_store_db",
  why: "This database can't be shared.",
  databaseBlock: CatalogDatabaseBlock.THIRD_PARTY_CATALOG,
  blockingCatalog: "dockwell (github.com/acme/apps)",
});
const storeSource = create(CatalogSourceInfoSchema, { name: "dockwell", also: ["mariadb"] });

describe("A server you run, shared because you pick it", () => {
  it("offers the engine's catalog entry when every database is refused and none can be made", async () => {
    const mysql = create(EntrySchema, { id: "mysql", name: "MySQL", category: "databases" });
    renderAt(
      "/catalog/wordpress/install",
      api([administered], { listCatalogEntries: () => ({ entries: [wordpress, mysql] }) }),
    );
    const picker = await screen.findByRole("group", { name: "Database" });
    expect(picker).toHaveTextContent("Nothing here can make one yet");
    expect(within(picker).getByRole("radio", { name: "db in cloud" })).toBeDisabled();
    expect(await within(picker).findByRole("link", { name: "MySQL in the catalog" })).toHaveAttribute(
      "href",
      "/catalog/mysql",
    );
  });

  it.each([
    { version: "0.11.0", action: "Upgrade agent", href: "/fleet-actions?servers=srv_old&action=upgrade" },
    { version: "0.11.0-dev", action: "Server updates", href: "/servers/srv_old/updates" },
  ])("offers $action for the older agent hosting a refused database", async ({ version, action, href }) => {
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_local", name: "hz-1" })),
      changed(aServer({ id: "srv_old", name: "web-2", agentBuild: { version: "0.10.0" } })),
      snapshotComplete,
    );
    const blocked = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      why: "Its server's agent needs updating first",
      servers: ["web-2"],
      databaseBlock: CatalogDatabaseBlock.AGENT_UPDATE_REQUIRED,
    });
    renderAt("/catalog/wordpress/install", {
      ...api([blocked]),
      servers: { watchServers: watch.stream },
      system: { getVersion: () => ({ build: { version } }) },
    });
    const picker = await screen.findByRole("group", { name: "Database" });
    expect(within(picker).getByRole("radio", { name: "db in data" })).toHaveAccessibleDescription(
      "Its server's agent is out of date",
    );
    expect(await within(picker).findByRole("link", { name: action })).toHaveAttribute("href", href);
  });

  it.each([
    { connection: Connection.UNREACHABLE, reason: "web-2 is down", action: "Copy the restart command" },
    { connection: Connection.PENDING, reason: "web-2 is waiting for its agent", action: "Copy the start command" },
  ])("uses the shared server state and $action for a disconnected database", async ({ connection, reason, action }) => {
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_old", name: "web-2", connection, agentBuild: { version: "0.10.0" } })),
      snapshotComplete,
    );
    const blocked = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      why: "Its server isn't connected",
      servers: ["web-2"],
      databaseBlock: CatalogDatabaseBlock.SERVER_NOT_CONNECTED,
    });
    renderAt("/catalog/wordpress/install", {
      ...api([blocked]),
      servers: { watchServers: watch.stream },
      system: { getVersion: () => ({ build: { version: "0.11.0" } }) },
    });
    const picker = await screen.findByRole("group", { name: "Database" });
    expect(await within(picker).findByRole("button", { name: action })).toBeEnabled();
    expect(within(picker).getByRole("radio", { name: "db in data" })).toHaveAccessibleDescription(reason);
    expect(within(picker).queryByRole("link", { name: /Upgrade agent|Server updates/ })).not.toBeInTheDocument();
  });

  it("keeps Upgrade agent visible and disabled while the install plan is being requested", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchServersResponse>();
    watch.push(changed(aServer({ id: "srv_old", name: "web-2", agentBuild: { version: "0.10.0" } })), snapshotComplete);
    const blocked = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      why: "Its server's agent needs updating first",
      servers: ["web-2"],
      databaseBlock: CatalogDatabaseBlock.AGENT_UPDATE_REQUIRED,
    });
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    let finish!: (res: { change: typeof change }) => void;
    const pending = new Promise<{ change: typeof change }>((resolve) => {
      finish = resolve;
    });
    const install = vi.fn(() => pending);
    renderAt("/catalog/wordpress/install", {
      ...api([ownMariaDB, blocked], { installCatalogEntry: install }),
      servers: { watchServers: watch.stream },
      system: { getVersion: () => ({ build: { version: "0.11.0" } }) },
    });
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    await user.click(await within(sheet).findByRole("button", { name: "Change database" }));
    expect(await within(sheet).findByRole("link", { name: "Upgrade agent" })).toHaveAttribute("href");
    try {
      await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
      await waitFor(() => expect(install).toHaveBeenCalledOnce());
      expect(within(sheet).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute("aria-disabled", "true");
      expect(within(sheet).queryByRole("link", { name: "Server updates" })).not.toBeInTheDocument();
    } finally {
      finish({ change });
      await screen.findByText("Install WordPress", { selector: "h2" });
    }
  });

  it("uses the server's English reason for an unknown refusal", async () => {
    const unknown = create(CatalogNeedOptionSchema, { ...sharedDB, why: "This database is reserved for reporting" });
    renderAt("/catalog/wordpress/install", api([unknown]));
    const picker = await screen.findByRole("group", { name: "Database" });
    expect(within(picker).getByRole("radio", { name: "db in data" })).toHaveAccessibleDescription(unknown.why);
  });

  it.each([
    { locale: "en" as const, name: "db in old", reason: "WordPress takes MariaDB ≥10.6" },
    { locale: "zh-CN" as const, name: "old 中的 db", reason: "WordPress 需要 MariaDB ≥10.6" },
  ])(
    "says what the app takes for a database outside the version range in $locale",
    async ({ locale, name, reason }) => {
      const old = create(CatalogNeedOptionSchema, {
        ...sharedDB,
        choice: "service:old/production/db",
        project: "old",
        version: "10.5",
        why: "The server's version is outside the allowed range",
        databaseBlock: CatalogDatabaseBlock.INCOMPATIBLE_VERSION,
      });
      await activateLocale(locale);
      try {
        renderAt("/catalog/wordpress/install", api([old]));
        const picker = await screen.findByRole("group", { name: "Database" });
        expect(within(picker).getByRole("radio", { name })).toHaveAccessibleDescription(reason);
      } finally {
        await activateLocale("en");
      }
    },
  );

  it("joins the two Chinese catalog sentences without a space", async () => {
    const dockwellDB = create(CatalogNeedOptionSchema, { ...sharedDB, ownCatalogDatabase: true });
    await activateLocale("zh-CN");
    try {
      renderAt("/catalog/wordpress/install", api([dockwellDB, storeDatabase]));
      const picker = await screen.findByRole("group", { name: "Database" });
      expect(within(picker).getByRole("radio", { name: "store-db 中的 db" })).toHaveAccessibleDescription(
        "来自 dockwell (github.com/acme/apps) 应用目录的升级可能会改动此数据库。请选择 Dockwell 自带的应用目录中的数据库。",
      );
    } finally {
      await activateLocale("en");
    }
  });

  it("shows the new Redis default beside Valkey, and opens its choices with a spaced Chinese label", async () => {
    const user = userEvent.setup();
    const entry = clone(EntrySchema, wordpress);
    entry.needs = [
      create(NeedSchema, {
        name: "db",
        label: "Cache",
        accepts: [
          { engine: Engine.REDIS, versions: ">=6.2" },
          { engine: Engine.VALKEY, versions: ">=7.2" },
        ],
      }),
    ];
    const needs = [
      create(CatalogNeedOptionSchema, { need: "db", choice: "new:redis", engine: Engine.REDIS, version: "8.10.3" }),
      create(CatalogNeedOptionSchema, { need: "db", choice: "new:valkey", engine: Engine.VALKEY, version: "9.2.1" }),
    ];
    await activateLocale("zh-CN");
    try {
      renderAt("/catalog/wordpress/install", api(needs, { getCatalogEntry: () => ({ entry, needs }) }));
      const row = await screen.findByRole("group", { name: "Cache" });
      expect(row).toHaveTextContent("Redis 8.10.3");
      await user.click(within(row).getByRole("button", { name: "更改 cache" }));
      const picker = screen.getByRole("group", { name: "Cache" });
      const redis = within(picker).getByRole("radio", { name: /Redis 8\.10\.3/ });
      const valkey = within(picker).getByRole("radio", { name: /Valkey 9\.2\.1/ });
      expect(redis.closest(".catalog-engines-list")).toContainElement(valkey);
      expect(redis).toBeChecked();
      await user.click(valkey);
      expect(valkey).toBeChecked();
    } finally {
      await activateLocale("en");
    }
  });

  it("is listed after the new ones, greyed with why where it can't be shared, and picked into the plan", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    const dockwellDatabase = create(CatalogNeedOptionSchema, { ...sharedDB, ownCatalogDatabase: true });
    const { container } = renderAt(
      "/catalog/wordpress/install",
      api([ownMariaDB, catalogMySQL, dockwellDatabase, administered, storeDatabase], {
        installCatalogEntry: (req) => {
          asked = req;
          return { change };
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Database" });
    expect(row).toHaveTextContent("New MariaDB 12.3.3 beside WordPress");
    await user.click(within(row).getByRole("button", { name: "Change database" }));
    const picker = within(sheet).getByRole("group", { name: "Database" });
    expect(picker).toHaveTextContent("Use one you have");
    expect(picker).toHaveTextContent("Shared with shop · each app has a user of its own");
    const off = within(picker).getByRole("radio", { name: /db in cloud/ });
    expect(off).toBeDisabled();
    const offered = within(picker).getByRole("radio", { name: "db in data" });
    expect(off.closest("label")?.className).toBe(offered.closest("label")?.className);
    expect(off.closest(".catalog-need-card")).toHaveClass("is-off");
    expect(offered.closest(".catalog-need-card")).not.toHaveClass("is-off");
    expect(offered).toHaveAccessibleDescription("Shared with shop · each app has a user of its own");
    expect(picker).toHaveTextContent("nextcloud signs in to it as its administrator");
    expect(within(picker).getByRole("radio", { name: /db in store-db/ })).toBeDisabled();
    expect(picker).toHaveTextContent(
      "Upgrades from the catalog dockwell (github.com/acme/apps) can change this database. Choose a database from Dockwell's own catalog.",
    );
    expect(within(picker).queryByRole("link", { name: "Install MariaDB" })).not.toBeInTheDocument();
    await user.click(offered);
    expect(offered).toBeChecked();
    await expectAccessible(container);
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.needs).toEqual({ db: "service:data/production/db" });
  });

  it("links to the engine in Dockwell's actual source when no database from it can be selected", async () => {
    const mysql = create(CatalogNeedOptionSchema, { ...sharedDB, engine: Engine.MYSQL, ownCatalogDatabase: true });
    const own = create(CatalogSourceInfoSchema, { name: "official", own: true, entries: ["mariadb"] });
    const { container } = renderAt(
      "/catalog/wordpress/install",
      api([mysql, storeDatabase], {
        listCatalogSources: () => ({ sources: [own, storeSource] }),
        listCatalogEntries: () => ({ entries: [create(EntrySchema, { id: "mariadb" })] }),
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const picker = await within(sheet).findByRole("group", { name: "Database" });
    expect(await within(picker).findByRole("link", { name: "Install MariaDB" })).toHaveAttribute(
      "href",
      "/catalog/mariadb/install?catalog=official",
    );
    const off = within(picker).getByRole("radio", { name: "db in store-db" });
    expect(off).toHaveAccessibleDescription(
      "Upgrades from the catalog dockwell (github.com/acme/apps) can change this database.",
    );
    expect(off.closest("label")).not.toContainElement(within(picker).getByRole("link", { name: "Install MariaDB" }));
    expect(picker).not.toHaveTextContent("Choose a database from Dockwell's own catalog.");
    await expectAccessible(container);
  });

  it("offers only one path to MariaDB when its refused card can link to the install", async () => {
    const own = create(CatalogSourceInfoSchema, { name: "official", own: true, entries: ["mariadb"] });
    renderAt(
      "/catalog/wordpress/install",
      api([storeDatabase], {
        listCatalogSources: () => ({ sources: [own, storeSource] }),
        listCatalogEntries: () => ({
          entries: [create(EntrySchema, { id: "mariadb" }), create(EntrySchema, { id: "mysql" })],
        }),
      }),
    );
    const picker = await screen.findByRole("group", { name: "Database" });
    expect(await within(picker).findByRole("link", { name: "Install MariaDB" })).toHaveAttribute(
      "href",
      "/catalog/mariadb/install?catalog=official",
    );
    expect(within(picker).queryByRole("link", { name: "MariaDB in the catalog" })).not.toBeInTheDocument();
    expect(within(picker).getByRole("link", { name: "MySQL in the catalog" })).toHaveAttribute(
      "href",
      "/catalog/mysql",
    );
  });

  it("links to restoring Dockwell's own catalog when a store has the engine ID and the dockwell source name", async () => {
    const store = create(CatalogSourceInfoSchema, { ...storeSource, entries: ["mariadb"], also: [] });
    renderAt(
      "/catalog/wordpress/install",
      api([storeDatabase], {
        listCatalogSources: () => ({ sources: [store] }),
        listCatalogEntries: () => ({ entries: [create(EntrySchema, { id: "mariadb" })] }),
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const picker = await within(sheet).findByRole("group", { name: "Database" });
    expect(await within(picker).findByRole("link", { name: "Add Dockwell's own catalog" })).toHaveAttribute(
      "href",
      "/catalog/sources#add-dockwell-catalog",
    );
    expect(within(picker).queryByRole("link", { name: "Install MariaDB" })).not.toBeInTheDocument();
  });

  it("says a shared Redis's apps can read and change each other's data, where the need sets no prefix", async () => {
    const sharedRedis = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      choice: "service:data/production/cache",
      engine: Engine.REDIS,
      version: "8.2.1",
      service: "cache",
      serviceId: "svc_cache",
      sharedWith: ["shop"],
    });
    renderAt("/catalog/wordpress/install", api([sharedRedis]));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const picker = await within(sheet).findByRole("group", { name: "Database" });
    expect(picker).toHaveTextContent("Shared with shop · its apps can read and change each other's data");
  });

  it("names the upgrade that lets another app's server be shared, plans it over the sheet, and offers the server once it's applied", async () => {
    const user = userEvent.setup();
    const kept = create(CatalogNeedOptionSchema, {
      need: "db",
      choice: "service:site/production/db",
      engine: Engine.MYSQL,
      version: "8.4.11",
      project: "site",
      environment: "production",
      service: "db",
      serviceId: "svc_site_db",
      why: "Ghost's release 4 keeps it in its own install",
      databaseBlock: CatalogDatabaseBlock.OWNED_BY_INSTALL,
      blockingApp: "Ghost",
      blockingRelease: 4,
      upgradeInstall: "prj_site",
      upgradeRelease: 5,
      upgradeApp: "Ghost",
    });
    const offered = create(CatalogNeedOptionSchema, {
      ...kept,
      why: "",
      databaseBlock: CatalogDatabaseBlock.UNSPECIFIED,
      blockingApp: "",
      blockingRelease: 0,
      upgradeInstall: "",
      upgradeRelease: 0,
      upgradeApp: "",
    });
    const needs = [ownMariaDB, catalogMySQL, kept];
    let upgraded = "";
    const change = create(ChangeSchema, {
      id: "chg_ghost",
      summary: "Upgrade Ghost to 6.72.0",
      state: ChangeState.PLANNED,
    });
    const { container } = renderAt(
      "/catalog/wordpress/install",
      api(needs, {
        upgradeCatalogInstall: (req) => {
          upgraded = req.id;
          // Once it's upgraded, the server reads as one that can be shared.
          needs[2] = offered;
          return { change };
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Database" });
    await user.click(within(row).getByRole("button", { name: "Change database" }));
    const picker = within(sheet).getByRole("group", { name: "Database" });
    expect(picker).toHaveTextContent("Ghost's release 4 keeps it in its own install");
    expect(within(picker).getByRole("radio", { name: "db in site" })).toBeDisabled();
    await expectAccessible(container);
    await user.click(within(picker).getByRole("button", { name: "Upgrade Ghost" }));
    await waitFor(() => expect(upgraded).toBe("prj_site"));
    expect(await screen.findByText("Upgrade Ghost to 6.72.0")).toBeVisible();
    // Back from the plan, the sheet asks again, and the server is offered.
    await user.click(within(sheet).getByRole("button", { name: "Cancel" }));
    const again = await within(sheet).findByRole("radio", { name: /db in site/ });
    expect(again).toBeEnabled();
  });

  it("explains why an app keeps its database in Chinese, including when an upgrade can't run", async () => {
    const user = userEvent.setup();
    const kept = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      why: "Part of Ghost's install, whose upgrades would change it",
      databaseBlock: CatalogDatabaseBlock.OWNED_BY_INSTALL,
      blockingApp: "Ghost",
    });
    const unfit = create(CatalogNeedOptionSchema, {
      ...kept,
      choice: "service:site/production/db",
      project: "site",
      why: "Ghost's release 4 keeps it in its own install. The next release can't run there",
      databaseBlock: CatalogDatabaseBlock.UPGRADE_ARCHITECTURE,
      blockingRelease: 4,
    });
    const unknown = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      choice: "service:other/production/db",
      project: "other",
      why: "An older server describes the reason in English",
    });
    const unfitWithArchitectures = create(CatalogNeedOptionSchema, {
      ...unfit,
      choice: "service:admin/production/db",
      project: "admin",
      upgradeArchitectures: ["arm64", "amd64"],
    });
    const upgradeable = create(CatalogNeedOptionSchema, {
      ...kept,
      choice: "service:blog/production/db",
      project: "blog",
      why: "Ghost's release 4 keeps it in its own install",
      blockingRelease: 4,
      upgradeInstall: "prj_blog",
      upgradeApp: "Ghost",
      upgradeRelease: 5,
    });
    await activateLocale("zh-CN");
    try {
      renderAt(
        "/catalog/wordpress/install",
        api([ownMariaDB, kept, unfit, unknown, upgradeable, unfitWithArchitectures]),
      );
      await user.click(await screen.findByRole("button", { name: "更改 database" }));
      expect(screen.getByRole("radio", { name: "data 中的 db" })).toHaveAccessibleDescription(
        "此数据库属于 Ghost 的安装，升级该应用时会改动此数据库",
      );
      expect(screen.getByRole("radio", { name: "site 中的 db" })).toHaveAccessibleDescription(
        "此数据库属于 Ghost 的安装，而新版应用无法在当前服务器上运行",
      );
      expect(screen.getByRole("radio", { name: "admin 中的 db" })).toHaveAccessibleDescription(
        "此数据库属于 Ghost 的安装，新版应用仅支持 arm64 或 amd64",
      );
      expect(screen.getByRole("radio", { name: "other 中的 db" })).toHaveAccessibleDescription("此数据库无法共享");
      const upgrade = screen.getByRole("button", { name: "升级 Ghost" });
      expect(upgrade.closest(".catalog-need-card")).toContainElement(
        screen.getByRole("radio", { name: "blog 中的 db" }),
      );
    } finally {
      await activateLocale("en");
    }
  });

  it("asks you to choose one where nothing new can be made", async () => {
    renderAt("/catalog/wordpress/install", api([sharedDB]));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const picker = await within(sheet).findByRole("group", { name: "Database" });
    expect(within(picker).getByRole("radio", { name: /db in data/ })).not.toBeChecked();
    expect(within(sheet).getByText("Choose its database to review the plan")).toBeVisible();
    expect(within(sheet).getByRole("button", { name: /Review plan/ })).toBeDisabled();
  });
});

it.each([
  { name: "S3", api: () => storageApi(), radio: /Media/, change: "Use a connection", unset: "On its own disk" },
  { name: "SMTP", api: () => mailApi(), radio: /Office relay/, change: "Change mail", unset: "Not set" },
])("draws every $name option as a card, with disabled styling for a refusal", async ({ api, radio, change, unset }) => {
  const styles = document.createElement("style");
  styles.textContent = readFileSync(resolve(import.meta.dirname, "Catalog.css"), "utf8");
  document.head.append(styles);
  try {
    renderAt("/catalog/wordpress/install", api());
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    await userEvent.click(await within(sheet).findByRole("button", { name: change }));
    const input = await within(sheet).findByRole("radio", { name: radio });
    expect(input).toBeDisabled();
    const card = input.closest(".catalog-need-card");
    if (!card) throw new Error("The connection has no card");
    expect(getComputedStyle(card).borderStyle).toBe("dashed");
    expect(within(sheet).getByRole("radio", { name: unset }).closest(".catalog-need-card")).toBeInTheDocument();
  } finally {
    styles.remove();
  }
});

describe("How apps sharing a server keep apart", () => {
  it("is a database each on SQL engines, and on Redis a key prefix only where every user there keeps to one", () => {
    const option = (engine: Engine, apart: boolean) =>
      create(CatalogNeedOptionSchema, {
        engine,
        keepsApart: apart,
        service: "cache",
        choice: "service:data/production/cache",
      });
    expect(keepsApart(option(Engine.POSTGRESQL, false))).toBe("databases");
    expect(keepsApart(option(Engine.REDIS, false))).toBe("no");
    expect(keepsApart(option(Engine.VALKEY, true))).toBe("prefixes");
  });
});

describe("Sharing a Redis whose apps keep apart without a prefix", () => {
  it("says whose data it would reach, in place of how its apps keep apart", async () => {
    const ending = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      choice: "service:data/production/cache",
      engine: Engine.REDIS,
      version: "8.2.1",
      service: "cache",
      serviceId: "svc_cache",
      sharedWith: ["shop"],
      keepsApart: false,
      endsApart: ["shop"],
    });
    renderAt("/catalog/wordpress/install", api([ending]));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const picker = await within(sheet).findByRole("group", { name: "Database" });
    expect(picker).toHaveTextContent("this one keeps no prefix: shop and it could read and change each other's data");
  });
});

// WordPress given optional storage, as ADR 0099 writes it: S3 that takes signed URLs.
const withStorage = create(EntrySchema, {
  ...wordpress,
  needs: [
    ...wordpress.needs,
    create(NeedSchema, {
      name: "storage",
      label: "Storage",
      kind: Kind.S3,
      optional: true,
      accepts: [{ kind: Kind.S3, features: [Feature.PRESIGNED_URLS] }],
      sets: [
        { name: "S3_BUCKET", part: Part.BUCKET },
        { name: "S3_SECRET_ACCESS_KEY", part: Part.SECRET_KEY },
      ],
    }),
  ],
});
const onItsOwnDisk = create(CatalogNeedOptionSchema, { need: "storage", choice: "unset" });
const uploads = create(CatalogNeedOptionSchema, {
  need: "storage",
  choice: "connection:uploads",
  connection: "uploads",
  connectionLabel: "Uploads",
});
const busy = create(CatalogNeedOptionSchema, {
  need: "storage",
  choice: "connection:media",
  connection: "media",
  connectionLabel: "Media",
  why: "it serves another app already, and isn't shared",
  connectionBlock: CatalogConnectionBlock.NOT_SHARED,
});

function storageApi(options = [onItsOwnDisk, uploads, busy], more: Api["catalog"] = {}, entry = withStorage): Api {
  const base = api([ownMariaDB, ...options], more);
  return {
    ...base,
    catalog: {
      ...base.catalog,
      getCatalogEntry: () => ({
        entry,
        project: "wordpress",
        values: { PORT: "8085" },
        parts: [{ service: "wordpress", image: "wordpress:7.1.3-apache", opens: true }],
        needs: [ownMariaDB, ...options],
      }),
      ...more,
    },
    connections: { listConnections: () => ({ connections: [] }) },
  };
}

describe("An app's storage as it's installed (ADR 0099)", () => {
  it("runs on its own disk by default, and takes a connection the new project may use, one that can't off with why", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    const { container } = renderAt(
      "/catalog/wordpress/install",
      storageApi(undefined, {
        installCatalogEntry: (req) => {
          asked = req;
          return { change };
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Storage" });
    expect(row).toHaveTextContent("On its own disk");
    await user.click(within(row).getByRole("button", { name: "Use a connection" }));
    const picker = within(sheet).getByRole("group", { name: "Storage" });
    expect(picker).toHaveTextContent("Needs signed URLs");
    expect(within(picker).getByRole("radio", { name: /On its own disk/ })).toBeChecked();
    const unavailable = within(picker).getByRole("radio", { name: "Media" });
    expect(unavailable).toBeDisabled();
    expect(unavailable).toHaveAccessibleDescription("Serves another app and isn't shared");
    await expectAccessible(container);
    await user.click(within(picker).getByRole("radio", { name: /Uploads/ }));
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.needs).toEqual({ db: "new:mariadb", storage: "connection:uploads" });
  });

  // ADR 0099: a shared connection another app uses is a way, and says it's shared.
  it("offers a shared connection another app uses, and says it's shared", async () => {
    const user = userEvent.setup();
    const shared = create(CatalogNeedOptionSchema, {
      ...busy,
      why: "",
      connectionBlock: CatalogConnectionBlock.UNSPECIFIED,
      connectionShared: true,
    });
    renderAt("/catalog/wordpress/install", storageApi([onItsOwnDisk, uploads, shared]));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    await user.click(await within(sheet).findByRole("button", { name: "Use a connection" }));
    const picker = within(sheet).getByRole("group", { name: "Storage" });
    const media = within(picker).getByRole("radio", { name: /Media/ });
    expect(media).toBeEnabled();
    expect(media.closest("label")).toHaveTextContent("Shared with other apps, each under its own prefix");
  });

  it("takes the only connection where the app can't run without storage", async () => {
    const required = create(CatalogNeedOptionSchema, { ...uploads });
    renderAt("/catalog/wordpress/install", storageApi([required]));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Storage" });
    expect(row).toHaveTextContent("Uploads");
    expect(within(row).getByRole("button", { name: "Change storage" })).toBeVisible();
  });

  it("opens the selected connection in Chinese with a space before its need label", async () => {
    const user = userEvent.setup();
    await activateLocale("zh-CN");
    try {
      renderAt("/catalog/wordpress/install", storageApi([uploads]));
      const row = await screen.findByRole("group", { name: "Storage" });
      await user.click(within(row).getByRole("button", { name: "更改 storage" }));
      const picker = screen.getByRole("group", { name: "Storage" });
      expect(within(picker).getByRole("radio", { name: /Uploads/ })).toBeChecked();
    } finally {
      await activateLocale("en");
    }
  });

  it("says no connection meets it yet where none can, and adds one from the sheet", async () => {
    const user = userEvent.setup();
    renderAt("/catalog/wordpress/install", storageApi([busy]));
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const picker = await within(sheet).findByRole("group", { name: "Storage" });
    expect(picker).toHaveTextContent("No connection meets it yet");
    expect(within(sheet).getByRole("button", { name: /Review plan/ })).toBeDisabled();
    await user.click(within(picker).getByRole("button", { name: "Add a connection" }));
    const adding = await screen.findByRole("dialog", { name: "Add a connection" });
    // It reaches the project this install makes, which the install's plan gives it.
    expect(adding).toHaveTextContent("for WordPress's project");
    // Exactly that project, as a line: more are given on Connections, later (slice 2 review, H2).
    await user.click(within(adding).getByRole("button", { name: /Advanced/ }));
    expect(adding).toHaveTextContent("ReachesWordPress's project, once it's installed");
    expect(within(adding).queryByRole("switch", { name: /Only some projects/ })).not.toBeInTheDocument();
    expect(within(adding).queryByRole("checkbox")).not.toBeInTheDocument();
  });
});

describe("Sharing a refused connection from the install picker", () => {
  const media = create(ConnectionInfoSchema, {
    name: "media",
    displayName: "Media",
    kind: LinkKind.S3,
    reach: ConnectionReach.EVERY,
    endpoint: "https://s3.example.com",
    bucket: "media",
    revision: 42n,
  });

  it("proposes a share, applies it and offers the shared bucket when you return", async () => {
    const user = userEvent.setup();
    let shared = false;
    let proposed: ProposeChangeRequest | undefined;
    const change = create(ChangeSchema, {
      id: "chg_share",
      summary: "Share the connection Media",
      state: ChangeState.PLANNED,
      plan: {
        fingerprint: "share-plan",
        resources: [{ resource: { kind: "connection", name: "media" }, action: PlanAction.UPDATE }],
      },
    });
    const base = storageApi();
    renderAt("/catalog/wordpress/install", {
      ...base,
      catalog: {
        ...base.catalog,
        getCatalogEntry: () => ({
          entry: withStorage,
          project: "wordpress",
          needs: [
            ownMariaDB,
            onItsOwnDisk,
            uploads,
            shared
              ? create(CatalogNeedOptionSchema, {
                  ...busy,
                  why: "",
                  connectionBlock: CatalogConnectionBlock.UNSPECIFIED,
                  connectionShared: true,
                })
              : busy,
          ],
        }),
      },
      connections: { listConnections: () => ({ connections: [{ ...media, shared }] }) },
      changes: {
        proposeChange: (req) => {
          proposed = req;
          return { change };
        },
        applyChange: () => {
          shared = true;
          return { change: { ...change, state: ChangeState.APPLIED } };
        },
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    await user.click(await within(sheet).findByRole("button", { name: "Use a connection" }));
    expect(within(sheet).getByRole("radio", { name: "Media" })).toBeDisabled();
    await user.click(await within(sheet).findByRole("button", { name: "Share it" }));
    await waitFor(() =>
      expect(proposed?.edits).toEqual([
        expect.objectContaining({
          resource: expect.objectContaining({ kind: "connection", name: "media" }),
          baseRevision: 42n,
          spec: expect.objectContaining({
            kind: {
              case: "connection",
              value: expect.objectContaining({
                shared: true,
                reach: ConnectionReach.EVERY,
                s3: expect.objectContaining({ endpoint: media.endpoint, bucket: media.bucket, secretKey: "" }),
              }),
            },
          }),
        }),
      ]),
    );
    expect(shared).toBe(false);
    await user.click(await screen.findByRole("button", { name: /Apply plan/ }));
    await user.click(await screen.findByRole("button", { name: "Back to WordPress" }));
    await waitFor(() => expect(within(sheet).getByRole("radio", { name: "Media" })).toBeEnabled());
  });

  it("links to the connection for a viewer who cannot share it", async () => {
    const user = userEvent.setup();
    renderAt("/catalog/wordpress/install", {
      ...storageApi(),
      auth: { getAuthState: () => authState({ user: { ...mira, role: Role.VIEWER } }) },
      connections: { listConnections: () => ({ connections: [media] }) },
    });
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    await user.click(await within(sheet).findByRole("button", { name: "Use a connection" }));
    expect(within(sheet).getByRole("link", { name: "Open connection" })).toHaveAttribute("href", "/connections/media");
    expect(within(sheet).queryByRole("button", { name: "Share it" })).not.toBeInTheDocument();
  });

  it("waits for the connection list before showing the card action", async () => {
    const user = userEvent.setup();
    let receiveConnections = () => {};
    const pending = new Promise<{ connections: (typeof media)[] }>((resolve) => {
      receiveConnections = () => resolve({ connections: [media] });
    });
    renderAt("/catalog/wordpress/install", {
      ...storageApi(),
      connections: { listConnections: () => pending },
    });
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    await user.click(await within(sheet).findByRole("button", { name: "Use a connection" }));
    expect(within(sheet).getByRole("radio", { name: "Media" })).toBeDisabled();
    expect(within(sheet).queryByRole("button", { name: "Share it" })).not.toBeInTheDocument();
    expect(within(sheet).queryByRole("link", { name: "Open connection" })).not.toBeInTheDocument();
    receiveConnections();
    expect(await within(sheet).findByRole("button", { name: "Share it" })).toBeEnabled();
  });
});

describe("The way the sheet shows is the way it sends (slice 2 review, H1)", () => {
  it("sends the connection the sheet shows, never a busy one listed first", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    // Required storage: the server lists connections by name, so a busy media comes first.
    const required = create(EntrySchema, {
      ...withStorage,
      needs: withStorage.needs.map((n) => (n.name === "storage" ? create(NeedSchema, { ...n, optional: false }) : n)),
    });
    const base = storageApi([busy, uploads], {
      getCatalogEntry: () => ({
        entry: required,
        project: "wordpress",
        values: { PORT: "8085" },
        parts: [{ service: "wordpress", image: "wordpress:7.1.3-apache", opens: true }],
        needs: [ownMariaDB, busy, uploads],
      }),
      installCatalogEntry: (req) => {
        asked = req;
        return { change };
      },
    });
    renderAt("/catalog/wordpress/install", base);
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Storage" });
    expect(row).toHaveTextContent("Uploads");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.needs["storage"]).toBe("connection:uploads");
  });
});

// WordPress given an optional mail server, as ADR 0099 writes one.
const withMail = create(EntrySchema, {
  ...wordpress,
  needs: [
    ...wordpress.needs,
    create(NeedSchema, {
      name: "mail",
      label: "Mail",
      kind: Kind.SMTP,
      optional: true,
      sets: [
        { name: "SMTP_HOST", part: Part.HOST },
        { name: "SMTP_PASSWORD", part: Part.PASSWORD },
      ],
    }),
  ],
});
const noMail = create(CatalogNeedOptionSchema, { need: "mail", choice: "unset" });
const relay = create(CatalogNeedOptionSchema, {
  need: "mail",
  choice: "connection:relay",
  connection: "relay",
  connectionLabel: "Resend · notes@example.com",
  connectionSender: "notes@example.com",
});
const plain = create(CatalogNeedOptionSchema, {
  need: "mail",
  choice: "connection:plain",
  connection: "plain",
  connectionLabel: "Office relay",
  why: "the app can't be told to require STARTTLS",
  connectionBlock: CatalogConnectionBlock.SMTP_STARTTLS_UNSUPPORTED,
});

function mailApi(more: Api["catalog"] = {}): Api {
  const options = [ownMariaDB, noMail, relay, plain];
  const base = api(options, more);
  return {
    ...base,
    catalog: {
      ...base.catalog,
      getCatalogEntry: () => ({
        entry: withMail,
        project: "wordpress",
        values: { PORT: "8085" },
        parts: [{ service: "wordpress", image: "wordpress:7.1.3-apache", opens: true }],
        needs: options,
      }),
      ...more,
    },
    connections: { listConnections: () => ({ connections: [] }) },
  };
}

describe("An app's mail as it's installed (ADR 0099)", () => {
  it("says on its page that it sends mail through a server you pick, with the way to pick one (#792)", async () => {
    renderAt("/catalog/wordpress", mailApi());
    const fact = await screen.findByText("Sends mail through a mail server, if you pick one");
    const row = fact.closest("li");
    if (!row) throw new Error("the fact is no list item");
    expect(within(row).getByRole("link", { name: "Pick one" })).toHaveAttribute("href", "/catalog/wordpress/install");
  });

  it("explains why the only mail server is unavailable and offers to add another", async () => {
    const needsMail = create(EntrySchema, {
      ...withMail,
      needs: withMail.needs.map((n) => (n.name === "mail" ? create(NeedSchema, { ...n, optional: false }) : n)),
    });
    const options = [ownMariaDB, plain];
    const base = api(options);
    renderAt("/catalog/wordpress/install", {
      ...base,
      catalog: {
        ...base.catalog,
        getCatalogEntry: () => ({
          entry: needsMail,
          project: "wordpress",
          values: { PORT: "8085" },
          parts: [{ service: "wordpress", image: "wordpress:7.1.3-apache", opens: true }],
          needs: options,
        }),
      },
      connections: { listConnections: () => ({ connections: [] }) },
    });
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Mail" });
    expect(row).toHaveTextContent("Uses STARTTLS, which WordPress can't be told to require");
    expect(within(row).getByRole("button", { name: "Add a mail server" })).toBeVisible();
  });

  it("installs with the only mail server that can meet it by default, with no mail a step away, and one that can't off with why", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    const { container } = renderAt(
      "/catalog/wordpress/install",
      mailApi({
        installCatalogEntry: (req) => {
          asked = req;
          return { change };
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    // The only one that can meet it is chosen at once (#792).
    const row = await within(sheet).findByRole("group", { name: "Mail" });
    expect(row).toHaveTextContent("Resend");
    await user.click(within(row).getByRole("button", { name: "Change mail" }));
    const picker = within(sheet).getByRole("group", { name: "Mail" });
    expect(picker).toHaveTextContent("Any mail server");
    expect(within(picker).getByRole("radio", { name: /Resend/ })).toBeChecked();
    expect(picker).toHaveTextContent("WordPress sends no mail");
    expect(
      within(picker)
        .getByRole("radio", { name: /Resend/ })
        .closest("label"),
    ).toHaveTextContent("Sends as notes@example.com");
    expect(within(picker).getByRole("radio", { name: /Office relay/ })).toBeDisabled();
    expect(picker).toHaveTextContent("Uses STARTTLS, which WordPress can't be told to require");
    await expectAccessible(container);
    await user.click(within(picker).getByRole("radio", { name: /Resend/ }));
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.needs).toEqual({ db: "new:mariadb", mail: "connection:relay" });
  });
});

describe.each(["en", "zh-CN"] as const)("Connection refusals in %s", (locale) => {
  it.each([
    {
      code: CatalogConnectionBlock.NOT_SHARED,
      need: "storage",
      en: "Serves another app and isn't shared",
      "zh-CN": "已供另一个应用使用，尚未开启共享",
    },
    {
      code: CatalogConnectionBlock.APP_NEEDS_BUCKET_ROOT,
      need: "storage",
      en: "This bucket already serves another app, and WordPress needs the whole bucket",
      "zh-CN": "这个存储桶已供另一个应用使用，而 WordPress 需要独占整个存储桶",
    },
    {
      code: CatalogConnectionBlock.BUCKET_PREFIX_NOT_ISOLATED,
      need: "storage",
      en: "Another app's files aren't isolated by a prefix, so they could mix with WordPress's",
      "zh-CN": "另一个应用的文件未用独立前缀隔离，可能和 WordPress 的文件混在一起",
    },
    {
      code: CatalogConnectionBlock.STORAGE_URL_UNSUPPORTED,
      need: "storage",
      en: "WordPress needs a single storage URL, which saved connections can't supply yet",
      "zh-CN": "WordPress 需要单个存储 URL，已保存的连接暂不支持这种格式",
    },
    {
      code: CatalogConnectionBlock.SMTP_STARTTLS_UNSUPPORTED,
      need: "mail",
      en: "Uses STARTTLS, which WordPress can't be told to require",
      "zh-CN": "此连接使用 STARTTLS，但无法将 WordPress 配置为强制使用 STARTTLS",
    },
    {
      code: CatalogConnectionBlock.SMTP_IMPLICIT_TLS_UNSUPPORTED,
      need: "mail",
      en: "Uses TLS from the start, but WordPress can't be told to use that mode",
      "zh-CN": "此连接从一开始就使用 TLS，但无法将 WordPress 配置为使用这种模式",
    },
    {
      code: CatalogConnectionBlock.SMTP_PLAINTEXT_UNSUPPORTED,
      need: "mail",
      en: "Uses unencrypted SMTP, but WordPress can't be told to go without TLS",
      "zh-CN": "此连接使用未加密的 SMTP，但无法将 WordPress 配置为在不使用 TLS 的情况下发送邮件",
    },
  ])("explains $en beside its disabled choice", async (test) => {
    const user = userEvent.setup();
    const mail = test.need === "mail";
    const url = test.code === CatalogConnectionBlock.STORAGE_URL_UNSUPPORTED;
    const refused = create(CatalogNeedOptionSchema, {
      ...(mail ? plain : busy),
      connectionBlock: test.code,
      why: url ? "" : "Legacy reason from the server",
    });
    const storage = clone(EntrySchema, withStorage);
    if (url) {
      const need = storage.needs.find((n) => n.name === test.need);
      if (!need) throw new Error("the fixture has no storage need");
      need.sets = [create(NeedSetSchema, { name: "S3_URL", part: Part.URL })];
    }
    await activateLocale(locale);
    try {
      renderAt(
        "/catalog/wordpress/install",
        mail
          ? mailApi({
              getCatalogEntry: () => ({
                entry: withMail,
                project: "wordpress",
                needs: [ownMariaDB, noMail, relay, refused],
              }),
            })
          : storageApi(url ? [onItsOwnDisk, refused] : [onItsOwnDisk, uploads, refused], {}, storage),
      );
      const row = await screen.findByRole("group", { name: mail ? "Mail" : "Storage" });
      const open = mail
        ? locale === "en"
          ? "Change mail"
          : "更改 mail"
        : locale === "en"
          ? "Use a connection"
          : "使用连接";
      await user.click(within(row).getByRole("button", { name: open }));
      const picker = screen.getByRole("group", { name: mail ? "Mail" : "Storage" });
      const radio = within(picker).getByRole("radio", { name: refused.connectionLabel });
      expect(radio).toBeDisabled();
      expect(radio).toHaveAccessibleDescription(test[locale]);
      expect(radio.closest(".catalog-need-card")).toHaveClass("is-off");
      expect(picker).not.toHaveTextContent("Legacy reason from the server");
      const add = mail
        ? locale === "en"
          ? "Add a mail server"
          : "添加邮件服务器"
        : locale === "en"
          ? "Add a connection"
          : "添加连接";
      if (url) {
        expect(within(picker).queryByRole("button", { name: add })).not.toBeInTheDocument();
      } else {
        expect(within(picker).getByRole("radio", { name: mail ? /Resend/ : "Uploads" })).toBeEnabled();
        const action = within(picker).getByRole("button", { name: add });
        expect(action).toBeEnabled();
        if (test.code === CatalogConnectionBlock.SMTP_STARTTLS_UNSUPPORTED) {
          await user.click(action);
          const form = await screen.findByRole("dialog", { name: locale === "en" ? "Add a connection" : "添加连接" });
          expect(within(form).getByRole("button", { name: "Resend" })).toBeVisible();
        }
      }
    } finally {
      await activateLocale("en");
    }
  });

  it("shows the short legacy reason and lets the person reveal the rest", async () => {
    const user = userEvent.setup();
    const legacy = create(CatalogNeedOptionSchema, { ...busy, connectionBlock: CatalogConnectionBlock.UNSPECIFIED });
    await activateLocale(locale);
    try {
      renderAt("/catalog/wordpress/install", storageApi([onItsOwnDisk, uploads, legacy]));
      const row = await screen.findByRole("group", { name: "Storage" });
      await user.click(within(row).getByRole("button", { name: locale === "en" ? "Use a connection" : "使用连接" }));
      const radio = screen.getByRole("radio", { name: "Media" });
      expect(radio).toBeDisabled();
      const card = radio.closest(".catalog-need-card");
      if (!card) throw new Error("the legacy option has no card");
      if (locale === "en") {
        expect(card).toHaveTextContent("It serves another app already");
      } else {
        expect(card).toHaveTextContent("这个连接无法满足应用的要求");
        expect(card).not.toHaveTextContent("It serves another app already");
      }
      expect(card).not.toHaveTextContent("isn't shared");
      await user.click(within(card as HTMLElement).getByRole("button", { name: locale === "en" ? "Why" : "原因" }));
      expect(card).toHaveTextContent("It serves another app already, and isn't shared");
    } finally {
      await activateLocale("en");
    }
  });
});

describe("An app's domain as it's installed (#792)", () => {
  const TUNNEL = "3f2d1c0b-4a5b-4c6d-8e7f-9a0b1c2d3e4f";
  const zoned = (more: Api["catalog"] = {}): Api => ({
    ...api(undefined, more),
    domains: {
      listDomains: () => ({ domains: [] }),
      listDnsProviders: () => ({
        providers: [
          {
            id: "dnp_1",
            name: "cloudflare",
            provider: "cloudflare",
            zones: ["example.com"],
            projects: [],
            strictZones: [],
          },
        ],
      }),
      checkDomain: () => ({
        cloudflare: {
          zone: "example.com",
          provider: "cloudflare",
          state: CloudflareName.FREE,
          way: RouteWay.SERVER_TUNNEL,
          ways: [{ way: RouteWay.SERVER_TUNNEL, tunnel: TUNNEL, tunnelName: "web-1" }, { way: RouteWay.PROXY }],
          sslMode: "full",
        },
      }),
    },
  });

  it("leads with a name under a connected zone, checked live, and plans its route with the install", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    renderAt(
      "/catalog/wordpress/install",
      zoned({
        installCatalogEntry: (req) => {
          asked = req;
          return { change };
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    expect(await within(sheet).findByRole("combobox", { name: "Zone" })).toHaveValue("example.com");
    expect(within(sheet).getByRole("textbox", { name: "Subdomain" })).toHaveValue("wordpress");
    expect(await within(sheet).findByText("Free in Dockwell and at Cloudflare", {}, { timeout: 3000 })).toBeVisible();
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.route).toMatchObject({
      domain: "wordpress.example.com",
      tls: "off",
      publish: { way: RouteWay.SERVER_TUNNEL, tunnel: TUNNEL, provider: "cloudflare" },
    });
  });

  it("stays on the server alone, saying why, where the server has no way in, and says why when asked for a domain anyway", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    const base = zoned({
      installCatalogEntry: (req) => {
        asked = req;
        return { change };
      },
    });
    const off = "web-1 has no public address and no tunnel";
    renderAt("/catalog/wordpress/install", {
      ...base,
      domains: {
        ...base.domains,
        checkDomain: () => ({
          cloudflare: {
            zone: "example.com",
            provider: "cloudflare",
            state: CloudflareName.FREE,
            way: RouteWay.SERVER_TUNNEL,
            ways: [{ way: RouteWay.SERVER_TUNNEL, off }],
            sslMode: "full",
          },
        }),
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Domain" }, { timeout: 3000 });
    expect(row).toHaveTextContent("Only on the server, at its port");
    expect(row).toHaveTextContent(off);
    await user.click(within(row).getByRole("button", { name: "Add a domain" }));
    expect(await within(sheet).findByRole("textbox", { name: "Subdomain" })).toHaveValue("wordpress");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    // Review plan never stops without a word: the reason is under the field.
    await waitFor(() => expect(within(sheet).getAllByText(off).length).toBeGreaterThan(0));
    expect(asked).toBeUndefined();
    await user.click(within(sheet).getByRole("button", { name: "Only on the server instead" }));
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.route).toBeUndefined();
  });

  it("stays on the server alone where no zone is connected, with a domain a step away", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    renderAt(
      "/catalog/wordpress/install",
      api(undefined, {
        installCatalogEntry: (req) => {
          asked = req;
          return { change };
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const row = await within(sheet).findByRole("group", { name: "Domain" });
    expect(row).toHaveTextContent("Only on the server, at its port");
    await user.click(within(row).getByRole("button", { name: "Add a domain" }));
    await user.type(within(sheet).getByRole("textbox", { name: /Domain/ }), "blog.example.org");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.route).toMatchObject({ domain: "blog.example.org" });
  });

  it("keeps the domain step open and shows the provider picker when two providers serve the zone", async () => {
    const user = userEvent.setup();
    let asked: InstallCatalogEntryRequest | undefined;
    const change = create(ChangeSchema, { id: "chg_wp", summary: "Install WordPress", state: ChangeState.PLANNED });
    const base = zoned({
      installCatalogEntry: (req) => {
        asked = req;
        return { change };
      },
    });
    renderAt("/catalog/wordpress/install", {
      ...base,
      domains: {
        ...base.domains,
        listDnsProviders: () => ({
          providers: [
            {
              id: "dnp_cf",
              name: "cloudflare",
              provider: "cloudflare",
              zones: ["example.com"],
              projects: [],
              strictZones: [],
            },
            {
              id: "dnp_hz",
              name: "hetzner",
              provider: "hetzner",
              zones: ["example.com"],
              projects: [],
              strictZones: [],
            },
          ],
        }),
        checkDomain: (req) => {
          if (req.publish?.provider === "hetzner") {
            return {
              cloudflare: {
                zone: "example.com",
                provider: "hetzner",
                providerKind: "hetzner",
                state: CloudflareName.FREE,
                way: RouteWay.OWN_HTTPS,
                ways: [{ way: RouteWay.OWN_HTTPS }],
              },
            };
          }
          return {
            cloudflare: {
              zone: "example.com",
              state: CloudflareName.AMBIGUOUS_PROVIDER,
              ways: [],
              providers: [
                { name: "cloudflare", provider: "cloudflare" },
                { name: "hetzner", provider: "hetzner" },
              ],
            },
          };
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "Install WordPress" });
    const picker = await within(sheet).findByRole("group", { name: "DNS provider" }, { timeout: 3000 });
    expect(within(sheet).queryByText("Only on the server, at its port")).not.toBeInTheDocument();
    await user.click(within(picker).getByRole("button", { name: /Use Hetzner DNS \(hetzner\)/ }));
    expect(await within(sheet).findByText("Free in Dockwell and at Hetzner", {}, { timeout: 3000 })).toBeVisible();
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toBeDefined());
    expect(asked?.route).toMatchObject({
      domain: "wordpress.example.com",
      tls: "",
      publish: { way: RouteWay.OWN_HTTPS, provider: "hetzner" },
    });
  });
});

describe("A database on another server", () => {
  it.each([
    {
      block: CatalogDatabaseBlock.AGENT_UPDATE_REQUIRED,
      server: "srv_app",
      action: "Upgrade agent",
      href: "/fleet-actions?servers=srv_app&action=upgrade",
      version: "0.11.0",
    },
    {
      block: CatalogDatabaseBlock.AGENT_UPDATE_REQUIRED,
      server: "srv_db",
      action: "Server updates",
      href: "/servers/srv_db/updates",
      version: "0.11.0-dev",
    },
    {
      block: CatalogDatabaseBlock.CACHE_AGENT_UPDATE_REQUIRED,
      server: "srv_db",
      action: "Upgrade agent",
      href: "/fleet-actions?servers=srv_db&action=upgrade",
      version: "0.11.0",
    },
    {
      block: CatalogDatabaseBlock.SERVER_NOT_CONNECTED,
      server: "srv_db",
      action: "Open the server",
      href: "/servers/srv_db",
      version: "0.11.0",
    },
  ])("shows $action for the blocked endpoint $server", async ({ block, server, action, href, version }) => {
    const user = userEvent.setup();
    const watch = feed<WatchServersResponse>();
    const build = { version: "0.10.0" };
    watch.push(
      changed(aServer({ id: "srv_app", name: "hz-1", agentBuild: build })),
      changed(aServer({ id: "srv_db", name: "web-2", agentBuild: build })),
      snapshotComplete,
    );
    const db = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      servers: ["web-2"],
      reach: [
        create(CatalogNeedReachSchema, {
          fromServerId: "srv_app",
          fromServer: "hz-1",
          toServerId: "srv_db",
          toServer: "web-2",
          block,
          blockingServerId: server,
        }),
      ],
    });
    renderAt("/catalog/wordpress/install", {
      ...api([db]),
      servers: { watchServers: watch.stream },
      system: { getVersion: () => ({ build: { version } }) },
    });
    const sheet = await screen.findByRole("dialog", { name: /Install WordPress/i });
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    const change = within(runsOn).queryByRole("button", { name: "Change where it runs" });
    if (change) await user.click(change);
    const app = within(runsOn).getByRole<HTMLInputElement>("checkbox", { name: /hz-1/ });
    if (!app.checked) await user.click(app);
    const other = within(runsOn).getByRole<HTMLInputElement>("checkbox", { name: /web-2/ });
    if (other.checked) await user.click(other);
    const picker = await within(sheet).findByRole("group", { name: "Database" });
    expect(await within(picker).findByRole("link", { name: action })).toHaveAttribute("href", href);
    expect(within(picker).queryByRole("link", { name: "Open db" })).toBeNull();
  });

  // The app runs on hz-1, and the databases on web-2: each says how hz-1 reaches it,
  // or why it can't, and one that's far says so with its two ways out (ADR 0134).
  it("reads each database by where the app runs", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_app", name: "hz-1" })),
      changed(aServer({ id: "srv_db", name: "web-2" })),
      snapshotComplete,
    );
    const reach = (rttMicros: number, block = CatalogDatabaseBlock.UNSPECIFIED) =>
      create(CatalogNeedReachSchema, {
        fromServerId: "srv_app",
        fromServer: "hz-1",
        toServerId: "srv_db",
        toServer: "web-2",
        rttMicros,
        far: rttMicros >= 10_000,
        block,
      });
    const near = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      choice: "service:data/production/near",
      service: "near",
      serviceId: "svc_near",
      engine: Engine.POSTGRESQL,
      version: "17.2",
      servers: ["web-2"],
      reach: [reach(800)],
    });
    const far = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      engine: Engine.POSTGRESQL,
      version: "17.2",
      servers: ["web-2"],
      reach: [reach(41_000)],
    });
    const down = create(CatalogNeedOptionSchema, {
      ...sharedDB,
      choice: "service:data/production/down",
      service: "down",
      serviceId: "svc_down",
      engine: Engine.POSTGRESQL,
      version: "17.2",
      servers: ["web-2"],
      reach: [reach(0, CatalogDatabaseBlock.NO_PRIVATE_PATH)],
    });
    renderAt("/catalog/wordpress/install", { ...api([down, far, near]), servers: { watchServers: watch.stream } });
    const sheet = await screen.findByRole("dialog", { name: /Install WordPress/ });
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    const change = within(runsOn).queryByRole("button", { name: "Change where it runs" });
    if (change) await user.click(change);
    const hz = within(runsOn).getByRole("checkbox", { name: /hz-1/ });
    if (!(hz as HTMLInputElement).checked) await user.click(hz);
    const web = within(runsOn).queryByRole("checkbox", { name: /web-2/ });
    if (web && (web as HTMLInputElement).checked) await user.click(web);
    const picker = await screen.findByRole("group", { name: "Database" });
    const usable = within(picker)
      .getAllByRole("radio")
      .map((r) => r.getAttribute("value"));
    // Nearest first, then the far one, then the one it can't reach.
    expect(usable.filter((v) => v?.startsWith("service:"))).toEqual([
      "service:data/production/near",
      "service:data/production/db",
      "service:data/production/down",
    ]);
    expect(within(picker).getByRole("radio", { name: "near in data" })).toHaveAccessibleDescription(
      "On web-2 · 0.8 ms · Shared with shop · each app has a user of its own",
    );
    expect(within(picker).getByRole("radio", { name: "db in data" })).toHaveAccessibleDescription(
      "db is 41 ms from hz-1, so each query waits that long",
    );
    expect(
      within(picker)
        .getByText(/db is 41 ms/)
        .closest(".catalog-need-latency")
        ?.querySelector(".dw-glyph"),
    ).not.toBeNull();
    expect(within(picker).getByRole("link", { name: "web-2" }).closest("p")).not.toBeNull();
    expect(within(picker).getByRole("button", { name: "Run on web-2" })).toBeEnabled();
    const blocked = within(picker).getByRole("radio", { name: "down in data" });
    expect(blocked).toBeDisabled();
    expect(blocked).toHaveAccessibleDescription("hz-1 has no working path to web-2, so WordPress can't reach down");
    expect(within(picker).getByRole("link", { name: "Open private network" })).toHaveAttribute("href", "/servers");
    // A database on the app's own server, as the far one's second way out.
    await user.click(within(picker).getByRole("button", { name: "Use a database on hz-1" }));
    expect(within(picker).queryByRole("radio", { name: "db in data" })).not.toBeInTheDocument();
    expect(within(picker).getByRole("button", { name: "Show databases on every server" })).toBeEnabled();
  });
});
