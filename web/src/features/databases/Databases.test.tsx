// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  BackupMethod,
  BackupPolicy_Drill,
  BackupPolicy_Every,
  BackupSchema,
  BackupState,
  type ChangeDatabasePasswordRequest,
  ChangeSchema,
  ChangeState,
  CompanionSchema,
  ContainerState,
  type CreateDatabaseUserRequest,
  type Database,
  DatabaseAccountSchema,
  DatabaseEngine,
  DatabaseReadingSchema,
  DatabaseSchema,
  Engine,
  EntrySchema,
  EventKind,
  LinkReachProblem,
  type ListBackupsRequest,
  PlanNoteSchema,
  type ProposeChangeRequest,
  type Resource,
  ResourceSchema,
  type RestoreBackupRequest,
  Role,
  type SetCatalogCompanionRequest,
  type SetDatabaseExternalAccessRequest,
  UpdateCheck,
  UpdateKind,
  UpdateSource,
  type UpgradeCatalogInstallRequest,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { expectAccessible } from "../../test/a11y";
import { anApp, ENV, places, projectPlaces, running, SERVER } from "../../test/apps";
import { authState, mira } from "../../test/auth";
import { webPlanned } from "../../test/changes";
import { expectNamesLinked } from "../../test/links";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, sample, snapshotComplete } from "../../test/servers";
import { gist } from "./DatabaseOverview";
import { balancedColumns } from "./DatabasesPage";
import { connectionURL, engineOfImage, externalConnectionURL } from "./useDatabases";

const now = Date.now();

function aDatabase(init: MessageInitShape<typeof DatabaseSchema> = {}): Database {
  const base: MessageInitShape<typeof DatabaseSchema> = {
    id: "svc_db",
    resource: { kind: "service", scope: ENV, name: "db" },
    engine: DatabaseEngine.POSTGRESQL,
    image: "postgres:17",
    version: "17",
    volume: "data",
    volumeId: "vol_data",
    port: 5432,
    host: "db",
    passwordSecret: "POSTGRES_PASSWORD",
    beside: ["adminer"],
    readings: [
      {
        serverId: SERVER,
        serverName: "hz-1",
        readTime: timestampFromDate(new Date(now)),
        version: "17.2",
        user: "postgres",
        sizeBytes: 9_400_000n,
        connections: 24n,
        maxConnections: 100n,
        uptimeSeconds: 7_200n,
        cacheHit: 0.992,
        databases: [
          { name: "postgres", owner: "postgres", sizeBytes: 7_500_000n, system: true },
          { name: "shop", owner: "shop", sizeBytes: 1_900_000n },
        ],
        users: [
          { name: "postgres", superuser: true, canSignIn: true, databases: ["postgres"] },
          { name: "shop", canSignIn: true, databases: ["shop"] },
        ],
      },
    ],
    newestBackup: {
      id: "bkp_1",
      volume: "data",
      volumeId: "vol_data",
      state: BackupState.DONE,
      method: BackupMethod.DUMP,
      database: "PostgreSQL",
      sizeBytes: 2_400_000n,
      startedAt: timestampFromDate(new Date(now - 3 * 3_600_000)),
      finishedAt: timestampFromDate(new Date(now - 3 * 3_600_000 + 4_000)),
    },
  };
  return create(DatabaseSchema, { ...base, ...init } as MessageInitShape<typeof DatabaseSchema>);
}

const cache = (): Database =>
  aDatabase({
    id: "svc_cache",
    resource: { kind: "service", scope: ENV, name: "cache" },
    engine: DatabaseEngine.REDIS,
    image: "redis:7",
    version: "7",
    volume: "",
    volumeId: "",
    port: 6379,
    host: "cache",
    passwordSecret: "",
    beside: [],
    newestBackup: undefined,
    readings: [
      {
        serverId: SERVER,
        serverName: "hz-1",
        version: "7.4.1",
        sizeBytes: 1_048_576n,
        connections: 2n,
        maxConnections: 10_000n,
        keys: 15n,
        uptimeSeconds: 60n,
      },
    ],
  });

const mongo = (reading: MessageInitShape<typeof DatabaseReadingSchema> = {}): Database =>
  aDatabase({
    id: "svc_docs",
    resource: { kind: "service", scope: ENV, name: "docs" },
    engine: DatabaseEngine.MONGODB,
    image: "mongo:8.0",
    version: "8.0",
    port: 27017,
    host: "docs",
    passwordSecret: "MONGO_INITDB_ROOT_PASSWORD",
    beside: ["shop"],
    newestBackup: undefined,
    readings: [
      {
        serverId: SERVER,
        serverName: "hz-1",
        version: "8.0.34",
        user: "root",
        sizeBytes: 356_352n,
        connections: 3n,
        maxConnections: 209_715n,
        uptimeSeconds: 3_538n,
        featureCompatibility: "7.0",
        databases: [
          { name: "admin", sizeBytes: 151_552n, system: true },
          { name: "shop", sizeBytes: 81_920n },
        ],
        users: [
          { name: "root", authDatabase: "admin", superuser: true, canSignIn: true },
          { name: "shopper", authDatabase: "shop", canSignIn: true, databases: ["shop"] },
        ],
        ...reading,
      },
    ],
  });

const postgres = create(EntrySchema, { id: "postgres", name: "PostgreSQL", category: "databases", version: "17.11" });
const mysql = create(EntrySchema, { id: "mysql", name: "MySQL", category: "databases", version: "8.4.11" });
const tunnel = create(EntrySchema, { id: "cloudflared", name: "Cloudflare Tunnel", category: "networking" });
// A tool that manages databases, among the catalog's databases, which makes none.
const adminer = create(EntrySchema, { id: "adminer", name: "Adminer", category: "databases", version: "6.2.0" });
// Another catalog's PostgreSQL, under another ID, and an app among the databases that
// brings one of its own (#599).
const storePostgres = create(EntrySchema, {
  id: "postgresql",
  name: "PostgreSQL",
  category: "databases",
  version: "18.7-alpine",
});
const metabase = create(EntrySchema, { id: "metabase", name: "Metabase", category: "databases", version: "0.56" });
const ENGINES: Record<string, Engine> = {
  postgres: Engine.POSTGRESQL,
  postgresql: Engine.POSTGRESQL,
  mysql: Engine.MYSQL,
};

/** A list of the catalog as the control plane answers New database, with each entry's engine (#723). */
const listed = (entries: readonly (typeof postgres)[]) => ({
  entries: [...entries],
  engines: Object.fromEntries(
    entries.flatMap((e): [string, Engine][] => {
      const engine = ENGINES[e.id];
      return engine === undefined ? [] : [[e.id, engine]];
    }),
  ),
});

/** What installing an entry runs: a database for an engine, an app for a tool, and an app with a database beside it. */
const catalogEntry = (req: { id: string }) => {
  const entry = [postgres, mysql, adminer, tunnel, storePostgres, metabase].find((e) => e.id === req.id) ?? postgres;
  const parts =
    req.id === "adminer"
      ? [{ service: "adminer", image: "adminer:6.2.0", opens: true }]
      : req.id === "metabase"
        ? [
            { service: "metabase", image: "metabase/metabase:0.56", opens: true },
            { service: "db", image: "postgres:17", database: true, engine: Engine.POSTGRESQL, volumes: ["data"] },
          ]
        : [
            {
              service: "db",
              image: `${req.id}:${entry.version}`,
              database: true,
              engine: ENGINES[req.id] ?? Engine.UNSPECIFIED,
              volumes: ["data"],
            },
          ];
  return { entry, project: req.id === "postgres" ? "postgres-2" : req.id, values: {}, parts };
};

/** 1Panel's store as a source, with its PostgreSQL and its Metabase. */
const onePanel = {
  name: "onepanel",
  store: "onepanel",
  source: { repository: "https://github.com/1Panel-dev/appstore", commit: "a".repeat(40) },
  entries: ["postgresql", "metabase"],
};

function api(databases: Database[], more: Api = {}): Api {
  const watch = feed<WatchServersResponse>();
  watch.push(changed(aServer({ id: SERVER, name: "hz-1" })), snapshotComplete);
  return {
    servers: { watchServers: watch.stream },
    resources: places(),
    health: running(...databases),
    catalog: {
      listCatalogEntries: () => listed([tunnel, adminer, postgres, mysql]),
      getCatalogEntry: catalogEntry,
    },
    backups: { previewBackup: () => ({ method: BackupMethod.DUMP, database: "PostgreSQL" }) },
    databases: {
      listDatabases: () => ({ databases }),
      getDatabase: (req) => {
        const found = databases.find((d) => d.id === req.id);
        if (!found) throw new ConnectError("there's no database", Code.NotFound);
        return { database: found };
      },
    },
    ...more,
  };
}

/** A database whose catalog's newer release can't be planned where it runs (#771). */
function unavailableUpgrade(): Api {
  const why = "17.12 doesn't run on the server db is on";
  const db = anApp(
    "db",
    "postgres:17",
    {},
    {
      id: "svc_db",
      update: {
        check: UpdateCheck.AVAILABLE,
        source: UpdateSource.CATALOG,
        available: [
          { kind: UpdateKind.MINOR, fromVersion: "17.11", toVersion: "17.12", catalogRelease: 2, unavailable: why },
        ],
      },
    },
  );
  return api([aDatabase({ catalogEntry: "postgres" })], {
    services: { listServices: () => ({ services: [db] }) },
    catalog: {
      listCatalogEntries: () => listed([postgres]),
      listCatalogInstalls: () => ({
        installs: [
          {
            projectId: "prj_pg",
            project: "postgres",
            environmentId: ENV,
            name: "PostgreSQL",
            pin: { entry: "postgres", version: "17.11", release: 1 },
            upgrade: { version: "17.12", release: 2 },
          },
        ],
      }),
    },
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("the databases list", () => {
  it("reads every engine's tile in one request, with no read of each entry, and holds their room meanwhile", async () => {
    let lists = 0;
    let withEngines = false;
    let reads = 0;
    let answer: (() => void) | undefined;
    const answered = new Promise<void>((resolve) => {
      answer = resolve;
    });
    localStorage.setItem("dockwell.databases.engines", "2");
    renderAt(
      "/databases",
      api([aDatabase()], {
        catalog: {
          listCatalogEntries: async (req) => {
            if (req.category === "databases") {
              lists++;
              withEngines = req.withEngines;
              await answered;
            }
            return listed([adminer, metabase, postgres, storePostgres, mysql]);
          },
          getCatalogEntry: (req) => {
            reads++;
            return catalogEntry(req);
          },
        },
      }),
    );
    // As many places as there were engines last time, while the catalog is read.
    const busy = await screen.findByRole("list", { name: "Engines" });
    await waitFor(() => expect(busy.querySelectorAll(".is-placeholder")).toHaveLength(2));
    answer?.();
    const tiles = await screen.findAllByRole("link", { name: /PostgreSQL|MySQL/ });
    expect(tiles).toHaveLength(2);
    expect(tiles[0]).toHaveTextContent("PostgreSQL");
    expect(tiles[1]).toHaveTextContent("MySQL");
    expect(lists).toBe(1);
    expect(withEngines).toBe(true);
    expect(reads).toBe(0);
    localStorage.removeItem("dockwell.databases.engines");
  });

  it("lists each database with what it says of itself, and how it's backed up", async () => {
    const { container } = renderAt("/databases", api([cache(), aDatabase()]));
    const table = await screen.findByRole("table", { name: "Databases" });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(2);
    expect(rows[1]).toHaveTextContent("db");
    expect(rows[1]).toHaveTextContent("PostgreSQL 17.2");
    expect(rows[1]).toHaveTextContent("9 MB");
    expect(rows[1]).toHaveTextContent("24 of 100");
    expect(rows[1]).toHaveTextContent("Not scheduled · 3 h ago");
    expect(rows[1]).toHaveTextContent("adminer");
    expect(rows[0]).toHaveTextContent("Redis 7.4.1");
    expect(rows[0]).toHaveTextContent("No volume");
    expect(screen.getByText("2 databases on hz-1")).toBeVisible();
    await expectAccessible(container);
  });

  it("holds the subtitle line while databases load (#1073, L1)", async () => {
    const { container } = renderAt(
      "/databases",
      api([], { databases: { listDatabases: () => new Promise(() => {}) } }),
    );
    await screen.findByRole("heading", { level: 1, name: "Databases" });
    expect(container.querySelector(".page-lead")).toBeInTheDocument();
  });

  it("says where each is in the backups too, where several in different projects share a name", async () => {
    renderAt(
      "/databases",
      api(
        [
          aDatabase({ id: "svc_shop", resource: { kind: "service", scope: "env_shop", name: "db" } }),
          aDatabase({ id: "svc_blog", resource: { kind: "service", scope: "env_blog", name: "db" } }),
        ],
        { resources: projectPlaces("shop", "blog") },
      ),
    );
    const backups = await screen.findByRole("region", { name: "Backups" });
    await waitFor(() =>
      expect([...backups.querySelectorAll(".databases-fact-place")].map((p) => p.textContent)).toEqual([
        "shop",
        "blog",
      ]),
    );
  });

  it("says where each is on a phone too, where several in different projects share a name", async () => {
    onPhone();
    renderAt(
      "/databases",
      api(
        [
          aDatabase({ id: "svc_shop", resource: { kind: "service", scope: "env_shop", name: "db" } }),
          aDatabase({ id: "svc_blog", resource: { kind: "service", scope: "env_blog", name: "db" } }),
        ],
        { resources: projectPlaces("shop", "blog") },
      ),
    );
    await waitFor(() => {
      const rows = [...document.querySelectorAll(".databases-phone-row")];
      expect(
        rows.map((r) => (r.textContent?.includes("shop") ? "shop" : r.textContent?.includes("blog") ? "blog" : "")),
      ).toEqual(["shop", "blog"]);
    });
  });

  it("names each app beside a database, and each server it's on, as a link to its page", async () => {
    const adminerApp = anApp("adminer", "adminer:5");
    renderAt(
      "/databases",
      api([cache(), aDatabase()], { services: { listServices: () => ({ services: [adminerApp] }) } }),
    );
    const table = await screen.findByRole("table", { name: "Databases" });
    expect(await within(table).findByRole("link", { name: "adminer" })).toHaveAttribute("href", "/apps/svc_adminer");
    expectNamesLinked(table, ["adminer", "hz-1"]);
  });

  it("shows what happened to them lately, from each one's own timeline", async () => {
    const asked: string[] = [];
    renderAt(
      "/databases",
      api([aDatabase()], {
        events: {
          listEvents: (req) => {
            asked.push(req.resourceId);
            return req.resourceId === "vol_data"
              ? {
                  events: [
                    {
                      id: "evt_1",
                      kind: EventKind.BACKUP,
                      action: "backup.taken",
                      time: timestampFromDate(new Date(now - 60_000)),
                      subject: { id: "vol_data", name: "data" },
                      backup: { id: "bkp_1", volume: "data", serverName: "hz-1", sizeBytes: 2_400_000n },
                    },
                  ],
                }
              : {};
          },
        },
      }),
    );
    const panel = await screen.findByRole("region", { name: "Recent activity" });
    expect(await within(panel).findByText("Backed up data")).toBeVisible();
    expect(within(panel).getByText(/MB · hz-1$/)).toBeVisible();
    expect(asked).toEqual(expect.arrayContaining(["svc_db", "vol_data"]));
  });

  it("names a backup in its activity by what it's of, so two databases' volumes called data read apart (#1206 audit's review, M2)", async () => {
    renderAt(
      "/databases",
      api([aDatabase()], {
        resources: projectPlaces("shop-data", "blog"),
        events: {
          listEvents: (req) =>
            req.resourceId === "vol_data"
              ? {
                  events: [
                    {
                      id: "evt_1",
                      kind: EventKind.BACKUP,
                      action: "backup.failed",
                      time: timestampFromDate(new Date(now - 60_000)),
                      subject: { id: "vol_data", name: "data", scope: "env_shop-data" },
                      backup: { id: "bkp_1", volume: "data", serverName: "hz-1", error: "disk full" },
                    },
                  ],
                }
              : {},
        },
      }),
    );
    const panel = await screen.findByRole("region", { name: "Recent activity" });
    expect(await within(panel).findByText("The backup of shop-data · data failed")).toBeVisible();
  });

  it("offers one tile for each engine, however many catalogs have it, and leaves out the tools and the apps that bring one", async () => {
    const { container } = renderAt(
      "/databases",
      api([aDatabase()], {
        catalog: {
          listCatalogEntries: () => listed([tunnel, adminer, metabase, postgres, storePostgres, mysql]),
          getCatalogEntry: catalogEntry,
          listCatalogSources: () => ({ sources: [onePanel] }),
        },
      }),
    );
    const engines = await screen.findByRole("list", { name: "Engines" });
    await waitFor(() => expect(engines).not.toHaveAttribute("aria-busy"));
    const tiles = within(engines).getAllByRole("link");
    expect(tiles.map((l) => l.querySelector(".databases-engine-name")?.textContent)).toEqual(["PostgreSQL", "MySQL"]);
    // Dockwell's own PostgreSQL is the one a tile makes, whatever version another catalog has.
    expect(tiles[0]).toHaveAttribute("href", "/databases?new=postgres");
    expect(tiles[0]).toHaveTextContent("17.11");
    expect(tiles[1]).toHaveAttribute("href", "/databases?new=mysql");
    expect(screen.getByRole("link", { name: "More in the catalog" })).toHaveAttribute(
      "href",
      "/catalog?category=databases",
    );
    expect(screen.getByRole("link", { name: "New database" })).toHaveAttribute("href", "/databases?new=postgres");
    await expectAccessible(container);
  });

  it("picks the version, and the catalog it comes from, in the sheet, Dockwell's own first", async () => {
    const user = userEvent.setup();
    renderAt(
      "/databases?new=postgres",
      api([aDatabase()], {
        catalog: {
          listCatalogEntries: () => listed([adminer, metabase, postgres, storePostgres, mysql]),
          getCatalogEntry: catalogEntry,
          listCatalogSources: () => ({ sources: [onePanel] }),
          installCatalogEntry: () => {
            throw new ConnectError("stop here", Code.FailedPrecondition);
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "New database" });
    const engine = within(sheet).getByRole("group", { name: "Engine" });
    await waitFor(() => expect(within(engine).getAllByRole("radio")).toHaveLength(2));
    expect(within(engine).queryByRole("radio", { name: /Metabase/ })).not.toBeInTheDocument();
    const version = await within(sheet).findByRole("group", { name: "Version" });
    const versions = within(version).getAllByRole("radio");
    expect(versions.map((r) => r.closest("label")?.textContent)).toEqual([
      expect.stringMatching(/^17\.11Dockwell's own$/),
      expect.stringMatching(/^18\.7-alpine1Panel/),
    ]);
    expect(versions[0]).toBeChecked();
    await user.click(versions[1] as HTMLElement);
    await waitFor(() => expect(within(sheet).getByRole("group", { name: "Name" })).toHaveTextContent("postgresql"));
    // Still PostgreSQL, and still the one sheet.
    expect(within(engine).getByRole("radio", { name: /PostgreSQL/ })).toBeChecked();
    expect(screen.getByRole("dialog", { name: "New database" })).toBe(sheet);
  });

  it("lays the tiles out in even rows at any width", () => {
    expect(balancedColumns(6, 1160, 16)).toBe(6);
    // Four fit, but two rows of three are even, where four and two aren't.
    expect(balancedColumns(6, 780, 16)).toBe(3);
    expect(balancedColumns(7, 780, 16)).toBe(4);
    expect(balancedColumns(4, 1160, 16)).toBe(4);
    expect(balancedColumns(5, 358, 8)).toBe(1);
    expect(balancedColumns(1, 1160, 16)).toBe(1);
    expect(balancedColumns(3, 0, 16)).toBe(1);
  });

  it("makes a new database from its defaults, with its engine picked from a list", async () => {
    const user = userEvent.setup();
    const asked: { id: string; project: string }[] = [];
    const { container } = renderAt(
      "/databases",
      api([aDatabase()], {
        catalog: {
          listCatalogEntries: () => listed([adminer, postgres, mysql]),
          getCatalogEntry: catalogEntry,
          installCatalogEntry: (req) => {
            asked.push({ id: req.id, project: req.project });
            throw new ConnectError("stop here", Code.FailedPrecondition);
          },
        },
      }),
    );
    await user.click(await screen.findByRole("link", { name: "New database" }));
    const sheet = await screen.findByRole("dialog", { name: "New database" });
    const engine = within(sheet).getByRole("group", { name: "Engine" });
    await waitFor(() => expect(within(engine).getByRole("radio", { name: /PostgreSQL/ })).toBeChecked());
    expect(within(engine).queryByRole("radio", { name: /Adminer/ })).not.toBeInTheDocument();
    expect(await within(sheet).findByRole("group", { name: "Name" })).toHaveTextContent("postgres-2");
    await expectAccessible(container);

    await user.click(within(engine).getByRole("radio", { name: /MySQL/ }));
    await waitFor(() => expect(within(sheet).getByRole("group", { name: "Name" })).toHaveTextContent("mysql"));
    expect(screen.getByRole("dialog", { name: "New database" })).toBe(sheet);
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toEqual([{ id: "mysql", project: "mysql" }]));
  });

  it("plans on the server with the most free memory, with none ticked by hand (#792, #793)", async () => {
    const user = userEvent.setup();
    const asked: string[][] = [];
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: SERVER, name: "hz-1", stats: sample(10, 7) })),
      changed(aServer({ id: "srv_2", name: "web-1", stats: sample(10, 1) })),
      snapshotComplete,
    );
    renderAt(
      "/databases",
      api([aDatabase()], {
        servers: { watchServers: watch.stream },
        catalog: {
          listCatalogEntries: () => listed([postgres]),
          getCatalogEntry: catalogEntry,
          installCatalogEntry: (req) => {
            asked.push([...req.servers]);
            throw new ConnectError("stop here", Code.FailedPrecondition);
          },
        },
      }),
    );
    await user.click(await screen.findByRole("link", { name: "New database" }));
    const sheet = await screen.findByRole("dialog", { name: "New database" });
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    expect(await within(runsOn).findByText("most free memory")).toBeVisible();
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(asked).toEqual([["srv_2"]]));
  });

  it("keeps the engine as it is while its plan is asked for", async () => {
    const user = userEvent.setup();
    let answer: () => void = () => {};
    renderAt(
      "/databases",
      api([aDatabase()], {
        catalog: {
          listCatalogEntries: () => listed([adminer, postgres, mysql]),
          getCatalogEntry: catalogEntry,
          installCatalogEntry: () =>
            new Promise((_, reject) => {
              answer = () => reject(new ConnectError("stop here", Code.FailedPrecondition));
            }),
        },
      }),
    );
    await user.click(await screen.findByRole("link", { name: "New database" }));
    const sheet = await screen.findByRole("dialog", { name: "New database" });
    const engine = within(sheet).getByRole("group", { name: "Engine" });
    await within(sheet).findByRole("group", { name: "Name" });
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() => expect(within(engine).getByRole("radio", { name: /MySQL/ })).toBeDisabled());
    answer();
    await waitFor(() => expect(within(engine).getByRole("radio", { name: /MySQL/ })).toBeEnabled());
    expect(within(engine).getByRole("radio", { name: /PostgreSQL/ })).toBeChecked();
  });

  it("offers the engines as the empty state's choices when there's no database yet", async () => {
    const { container } = renderAt("/databases", api([]));
    const empty = (await screen.findByRole("heading", { level: 2, name: "No databases yet" })).closest(
      ".empty-state",
    ) as HTMLElement;
    const engines = await within(empty).findByRole("list", { name: "Engines" });
    await waitFor(() => expect(within(engines).getAllByRole("link")).toHaveLength(2));
    expect(within(empty).getByRole("link", { name: "More in the catalog" })).toBeVisible();
    // The tiles are the way in: no second row of them, and no button beside them.
    expect(screen.queryByRole("heading", { name: "Create a database" })).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "New database" })).not.toBeInTheDocument();
    await expectAccessible(container);
  });

  it("names the databases in containers Dockwell didn't make, each a link to where it's taken on", async () => {
    renderAt(
      "/databases",
      api([], {
        containers: {
          listContainers: () => ({
            containers: [
              { id: "c1", name: "pg-legacy", image: "postgres:16-alpine", state: ContainerState.RUNNING },
              { id: "c2", name: "nginx", image: "nginx:1.27", state: ContainerState.RUNNING },
            ],
          }),
        },
      }),
    );
    const note = await screen.findByText("1 database runs in a container Dockwell didn't make");
    const callout = note.closest(".dw-callout") as HTMLElement;
    const link = within(callout).getByRole("link", { name: "pg-legacy" });
    expect(link).toHaveAttribute("href", `/servers/${SERVER}/containers/pg-legacy`);
    expect(within(callout).queryByText("nginx")).toBeNull();
  });

  it("says when a database didn't answer, beside what the others said", async () => {
    const quiet = aDatabase({
      readings: [
        { serverId: SERVER, serverName: "hz-1", unread: "PostgreSQL isn't running, so it can't say how it is" },
      ],
    });
    renderAt("/databases", api([quiet]));
    const table = await screen.findByRole("table", { name: "Databases" });
    const row = within(table).getAllByRole("row")[1] as HTMLElement;
    expect(row).toHaveTextContent("PostgreSQL 17");
    expect(within(row).getAllByText("PostgreSQL isn't running, so it can't say how it is")).not.toHaveLength(0);
  });

  it("opens a database's page from its row", async () => {
    const user = userEvent.setup();
    const { router } = renderAt("/databases", api([aDatabase()]));
    const table = await screen.findByRole("table", { name: "Databases" });
    await user.click(within(table).getByText("db"));
    await waitFor(() => expect(router.state.location.pathname).toBe("/databases/svc_db"));
    expect(await screen.findByRole("heading", { level: 1, name: "db" })).toBeVisible();
  });

  it("stacks rows on a phone", async () => {
    onPhone();
    renderAt("/databases", api([aDatabase()]));
    const row = await screen.findByRole("link", { name: /^db/ });
    expect(row).toHaveAttribute("href", "/databases/svc_db");
    expect(row).toHaveTextContent("PostgreSQL 17.2");
    expect(row).toHaveTextContent("9 MB");
  });

  it("reads in Chinese", async () => {
    await activateLocale("zh-CN");
    try {
      renderAt("/databases", api([aDatabase()]));
      expect(await screen.findByRole("heading", { level: 2, name: "创建数据库" })).toBeVisible();
      expect(screen.getByRole("link", { name: "新建数据库" })).toBeVisible();
      expect(screen.getByText(/PostgreSQL.*，未安排/)).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });
});

describe("a database's page", () => {
  it("keeps a linked cache reader, its port and its repair on the overview beside private-access wording", async () => {
    const db = aDatabase({ engine: DatabaseEngine.VALKEY, port: 6379, image: "valkey/valkey:8" });
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: SERVER, name: "hz-1" })),
      changed(aServer({ id: "srv_db", name: "vps-2" })),
      snapshotComplete,
    );
    const base = api([db]);
    renderAt("/databases/svc_db", {
      ...base,
      servers: { watchServers: watch.stream },
      services: { listServices: () => ({ services: [anApp("web", "nginx:alpine")] }) },
      databases: {
        ...base.databases,
        listLinkReach: () => ({
          links: [
            {
              app: "web",
              environmentId: ENV,
              link: "cache",
              reach: [{ serverId: SERVER, server: "hz-1", problem: LinkReachProblem.REFUSED, problemPort: 6379 }],
            },
          ],
        }),
      },
    });
    const region = await screen.findByRole("region", { name: "Apps on other servers" });
    expect(within(region).getByRole("link", { name: "web" })).toHaveAttribute("href", "/apps/svc_web");
    expect(region.querySelector(".link-reach-warning code")).toHaveTextContent("6379");
    expect(within(region).getByRole("link", { name: "Open db's logs" })).toHaveAttribute("href", "/apps/svc_db/logs");
    expect(screen.getByText("Off. Private connections still work")).toBeVisible();
  });

  it("offers an upgrade for the primary when its agent cannot enforce the reviewed WAL cap", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: SERVER, name: "web-2" })),
      changed(aServer({ id: "srv_other", name: "web-3" })),
      snapshotComplete,
    );
    const base = api([aDatabase()]);
    const other = "srv_other";
    renderAt("/databases/svc_db", {
      ...base,
      servers: { watchServers: watch.stream },
      databases: {
        ...base.databases,
        listDatabaseReplicas: () => ({ meshEnabled: true, candidates: [{ serverId: other, serverName: "web-3" }] }),
        addDatabaseReplica: () => {
          throw new ConnectError("update the primary", Code.FailedPrecondition, {
            "Dockwell-Error": "replica_agent_outdated",
            "Dockwell-Server-Id": SERVER,
            "Dockwell-Server-Name": "web-2",
          });
        },
      },
    });
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Add a replica on web-3" }));
    expect(await screen.findByText("web-2's agent needs an update to add a replica")).toBeVisible();
    const upgrade = screen.getByRole("link", { name: "Upgrade agent" });
    const search = new URL(upgrade.getAttribute("href") ?? "", "https://example.com").searchParams;
    expect(search.get("servers")).toBe(SERVER);
    expect(search.get("action")).toBe("upgrade");
  });

  it("names the retired primaries and distinguishes removed servers from revoked servers", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: SERVER, name: "hz-1" })),
      changed(aServer({ id: "srv_standby", name: "hz-2" })),
      snapshotComplete,
    );
    const base = api([aDatabase()]);
    renderAt("/databases/svc_db", {
      ...base,
      servers: { watchServers: watch.stream },
      databases: {
        ...base.databases,
        listDatabaseReplicas: () => ({
          meshEnabled: true,
          replicas: [
            { serverId: "srv_removed", serverName: "web-2", state: "fence_removed" },
            { serverId: "srv_revoked", serverName: "web-3", state: "fence_revoked" },
          ],
        }),
      },
    });
    expect(
      await screen.findByText("The old primary may still accept writes. Stop the old primary on web-2."),
    ).toBeVisible();
    // A revoked server still has a page, so its row leads there, naming it; a removed one has none to open.
    expect(screen.getByRole("link", { name: "Open web-3 to stop the old primary" })).toBeVisible();
    expect(screen.getByText("Server removed before fencing")).toBeVisible();
    expect(screen.getByText("Server revoked before fencing")).toBeVisible();
  });

  it("shows its numbers, how it's backed up, and what to connect with, its password masked", async () => {
    const { container } = renderAt("/databases/svc_db", api([aDatabase()]));
    expect(await screen.findByRole("heading", { level: 1, name: "db" })).toBeVisible();
    expect(screen.getByText(/PostgreSQL 17\.2 · beside adminer · backed up 3 h ago/)).toBeVisible();
    expect(screen.getByText("24")).toBeVisible();
    expect(screen.getByText("of 100")).toBeVisible();
    expect(screen.getByText("99.2")).toBeVisible();
    const card = screen.getByRole("region", { name: "Connect" });
    expect(within(card).getByText("postgres", { selector: "code" })).toBeVisible();
    expect(within(card).getByText("5432")).toBeVisible();
    expect(within(card).getByText("postgres://postgres:••••••••••••@db:5432/shop")).toBeVisible();
    expect(within(card).getByText("POSTGRES_PASSWORD").closest(".dw-conn-hint")).toHaveTextContent(
      "Kept in the secret POSTGRES_PASSWORD",
    );
    expect(await screen.findByText(/PostgreSQL's own dump, while it runs: nothing stops/)).toBeVisible();
    await expectAccessible(container);
  });

  it("copies its connection string without the password until it's revealed", async () => {
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
    renderAt("/databases/svc_db", api([aDatabase()]));
    await user.click(await screen.findByRole("button", { name: "Copy connection string, without the password" }));
    expect(writeText).toHaveBeenCalledWith("postgres://postgres@db:5432/shop");
  });

  it("says where a password kept in its own environment is, with nothing to reveal", async () => {
    renderAt("/databases/svc_db", api([aDatabase({ passwordSecret: "" })]));
    const card = await screen.findByRole("region", { name: "Connect" });
    expect(within(card).getByText(/Its password is in its own environment, sealed/)).toBeVisible();
    expect(within(card).queryByRole("button", { name: "Reveal password" })).toBeNull();
  });

  it("reveals the password from its secret, and copies it in the connection string", async () => {
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
    const revealed: string[] = [];
    renderAt(
      "/databases/svc_db",
      api([aDatabase()], {
        variables: {
          listVariables: () => ({
            environmentId: ENV,
            variables: [{ id: "sec_pg", name: "POSTGRES_PASSWORD", secret: true, revision: 1n }],
          }),
          revealSecret: (req: { id: string }) => {
            revealed.push(req.id);
            return { value: "pa ss/word", revision: 1n };
          },
        },
      }),
    );
    const card = await screen.findByRole("region", { name: "Connect" });
    await user.click(await within(card).findByRole("button", { name: "Reveal password" }));
    expect(await within(card).findByText("pa ss/word")).toBeVisible();
    expect(revealed).toEqual(["sec_pg"]);
    expect(within(card).getByText("postgres://postgres:pa%20ss%2Fword@db:5432/shop")).toBeVisible();
    await user.click(within(card).getByRole("button", { name: "Copy connection string" }));
    expect(writeText).toHaveBeenCalledWith("postgres://postgres:pa%20ss%2Fword@db:5432/shop");
    await user.click(within(card).getByRole("button", { name: "Hide" }));
    expect(within(card).queryByText("pa ss/word")).toBeNull();
  });

  it("leaves Reveal in place for a viewer, off, with why", async () => {
    renderAt("/databases/svc_db", {
      ...api([aDatabase()], {
        variables: {
          listVariables: () => ({
            environmentId: ENV,
            variables: [{ id: "sec_pg", name: "POSTGRES_PASSWORD", secret: true, revision: 1n }],
          }),
        },
      }),
      auth: { getAuthState: () => authState({ user: { ...mira, role: Role.VIEWER } }) },
    });
    const card = await screen.findByRole("region", { name: "Connect" });
    const reveal = await within(card).findByRole("button", { name: "Reveal password" });
    await waitFor(() => expect(reveal).toHaveAttribute("aria-disabled", "true"));
    expect(reveal).toHaveAccessibleDescription(/developer or more/);
  });

  it("counts a group that can't sign in as a user, and says so", async () => {
    const db = aDatabase();
    db.readings[0]?.users.push(create(DatabaseAccountSchema, { name: "readers", canSignIn: false }));
    renderAt("/databases/svc_db/users", api([db]));
    expect(await screen.findByText("3 users of db, 2 of whom can sign in")).toBeVisible();
    const table = screen.getByRole("table", { name: "Users of db" });
    expect(within(table).getByText("readers", { selector: ".databases-name" }).closest("tr")).toHaveTextContent(
      "Can't sign in",
    );
  });

  it("lists who can sign in and what each user owns without repeating the Databases table (#1073, G10)", async () => {
    const db = aDatabase();
    renderAt("/databases/svc_db/users", api([db]));
    const users = await screen.findByRole("table", { name: "Users of db" });
    const rows = within(users).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent(/^postgresCan do anythingpostgres/);
    expect(rows[1]).toHaveTextContent(/^shopSigns inshop/);
    expect(screen.queryByRole("table", { name: "Databases in db" })).toBeNull();
    expect(screen.getByRole("link", { name: /Users/ })).toHaveTextContent("2");
  });

  it("shows a MongoDB with its users' databases, its features and how its backups stand", async () => {
    const { container } = renderAt("/databases/svc_docs", api([mongo()]));
    expect(await screen.findByRole("heading", { level: 1, name: "docs" })).toBeVisible();
    expect(await screen.findByText("mongodb://root:••••••••••••@docs:27017/?authSource=admin")).toBeVisible();
    // What it says of upgrades and backups is facts on a line, not a paragraph.
    expect(
      screen.getByText(
        "Data at 7.0's features, which its next upgrade raises · Runs alone: a backup isn't one moment while something writes",
      ),
    ).toBeVisible();
    // The overview previews users and links to their full list.
    expect(screen.queryByRole("table", { name: "Users of docs" })).toBeNull();
    expect(screen.getByRole("table", { name: "2 users · 1 database of your own" })).toBeVisible();
    expect(screen.getByRole("link", { name: "Open users" })).toHaveAttribute("href", "/databases/svc_docs/users");
    expect(screen.queryByText(/lets anyone in/)).toBeNull();
    // Nor a new password: MongoDB keeps its root user's in its data, which a new secret wouldn't change.
    expect(screen.queryByRole("button", { name: "Change password" })).toBeNull();
    await expectAccessible(container);
  });

  it("offers no way to add a MongoDB user on its Users tab either", async () => {
    renderAt("/databases/svc_docs/users", api([mongo()]));
    const users = await screen.findByRole("table", { name: "Users of docs" });
    expect(
      within(users)
        .getAllByRole("row")
        .slice(1)
        .map((r) => r.textContent),
    ).toEqual(["rootadminCan do anythingNone of their own", "shoppershopSigns inshop"]);
    // Dockwell makes no MongoDB users yet, so there's nothing to add, no secret to name, and no menu.
    expect(within(users).queryByRole("columnheader", { name: "Password in" })).toBeNull();
    expect(within(users).queryByRole("button", { name: /^Actions for/ })).toBeNull();
    expect(screen.getByText(/Dockwell can't add a MongoDB user yet/)).toHaveTextContent(
      "Dockwell can't add a MongoDB user yet. Add one with db.createUser in mongosh.",
    );
    expect(screen.queryByRole("button", { name: "Add a user" })).toBeNull();
    expect(screen.getByText(/can't add a MongoDB user yet/)).toBeVisible();
  });

  it("warns of a MongoDB that checks no one, and leads to where that's put right", async () => {
    renderAt("/databases/svc_docs", api([mongo({ checksNoOne: true, user: "", users: [], replicaSet: "rs0" })]));
    expect(await screen.findByText("MongoDB lets anyone in")).toBeVisible();
    // A member that checks sign-ins needs a key file, or it won't start.
    expect(screen.getByText(/every member of rs0 shares, make a root user, then set/)).toHaveTextContent(
      "Give it a --keyFile every member of rs0 shares, make a root user, then set MONGO_INITDB_ROOT_USERNAME and MONGO_INITDB_ROOT_PASSWORD.",
    );
    expect(screen.getByRole("link", { name: "Its environment" })).toHaveAttribute("href", "/apps/svc_docs/environment");
    expect(screen.getByText("mongodb://docs:27017")).toBeVisible();
    // No user to sign in as, and no password: the card says so instead of an empty row.
    expect(screen.queryByRole("term", { name: "User" })).toBeNull();
    expect(screen.queryByText("User", { selector: "dt" })).toBeNull();
    expect(
      screen.getByText(/Replica set rs0: each backup is one moment, and can't be restored into a member yet$/),
    ).toBeVisible();
    // It takes no password, so the page doesn't say one is kept sealed.
    expect(screen.getByText("It takes no password, as it checks no one.")).toBeVisible();
    expect(screen.queryByText(/keeps sealed and never shows/)).toBeNull();
  });

  it("offers to set a ClickHouse password and limit logs while keeping external access closed", async () => {
    const db = aDatabase({
      engine: DatabaseEngine.CLICKHOUSE,
      image: "clickhouse:25.8",
      passwordSecret: "",
      readings: [{ serverId: SERVER, user: "default", checksNoOne: true, clickhouseUnboundedLogs: true }],
    });
    renderAt("/databases/svc_db", api([db]));
    expect(await screen.findByText("ClickHouse takes no password")).toBeVisible();
    expect(screen.getByRole("button", { name: "Set a password" })).toBeVisible();
    expect(screen.getByRole("button", { name: "Limit log growth" })).toBeVisible();
    expect(screen.queryByRole("region", { name: "External access" })).toBeNull();
    expect(screen.queryByText("ClickHouse stores a readable password in its data")).toBeNull();
  });

  it.each([false, true])("offers ClickHouse external access only with verification %s", async (verified) => {
    const db = aDatabase({
      engine: DatabaseEngine.CLICKHOUSE,
      image: "clickhouse:25.8",
      passwordSecret: "CLICKHOUSE_PASSWORD",
      readings: [{ serverId: SERVER, user: "default", clickhousePasswordVerified: verified }],
    });
    renderAt("/databases/svc_db", api([db]));
    expect(await screen.findByRole("heading", { level: 1, name: "db" })).toBeVisible();
    if (verified) {
      expect(await screen.findByRole("region", { name: "External access" })).toBeVisible();
    } else {
      expect(screen.queryByRole("region", { name: "External access" })).toBeNull();
    }
  });

  it("says why it can't tell how it is, and keeps the rest", async () => {
    const quiet = aDatabase({
      readings: [
        {
          serverId: SERVER,
          serverName: "hz-1",
          unread: "PostgreSQL refused Dockwell's sign-in with what its environment holds",
        },
      ],
    });
    renderAt("/databases/svc_db", api([quiet]));
    expect(await screen.findByText("PostgreSQL didn't say how it is")).toBeVisible();
    expect(screen.getByText(/refused Dockwell's sign-in/)).toBeVisible();
    expect(screen.getByText("postgres://postgres:••••••••••••@db:5432/postgres")).toBeVisible();
    expect(screen.queryByRole("table", { name: "Users of db" })).toBeNull();
  });

  it("says what a refusal comes to in a line, with the whole of what it said on asking", async () => {
    const user = userEvent.setup();
    const said =
      "can't run PostgreSQL's own tools in its container: OCI runtime exec failed: \"sh -c export PGPASSWORD=...\"";
    renderAt(
      "/databases/svc_db",
      api([aDatabase({ readings: [{ serverId: SERVER, serverName: "hz-1", unread: said }] })]),
    );
    expect(await screen.findByText("Can't run PostgreSQL's own tools in its container")).toBeVisible();
    expect(screen.queryByText(said)).not.toBeVisible();
    await user.click(screen.getByText("What it said"));
    expect(screen.getByText(said)).toBeVisible();
    expect(gist("PostgreSQL isn't running")).toBe("PostgreSQL isn't running");
    expect(gist("it refused. Dockwell signs in as its image does")).toBe("It refused");
  });

  it("says a backup copies its files, when its server says it takes no dump", async () => {
    const db = aDatabase({ engine: DatabaseEngine.MARIADB, image: "mariadb:11", version: "11", port: 3306 });
    renderAt(
      "/databases/svc_db",
      api([db], { backups: { previewBackup: () => ({ method: BackupMethod.COPY, running: ["db"] }) } }),
    );
    expect(await screen.findByText(/A copy of its files, which stops it a moment/)).toBeVisible();
    expect(screen.queryByText(/own dump/)).toBeNull();
  });

  it("says which server its numbers are from, when it runs on several, and asks that one how it backs up", async () => {
    const db = aDatabase();
    const first = db.readings[0];
    if (first) db.readings.push(create(DatabaseReadingSchema, { ...first, serverId: "srv_2", serverName: "hz-2" }));
    renderAt(
      "/databases/svc_db",
      api([db], {
        backups: {
          previewBackup: (req) => {
            if (req.server !== SERVER)
              throw new ConnectError("data is on hz-1 and hz-2. Say which", Code.InvalidArgument);
            return { method: BackupMethod.DUMP, database: "PostgreSQL" };
          },
        },
      }),
    );
    expect(
      await screen.findByText("Its numbers, databases and users are as hz-1 says, one of the 2 servers it runs on."),
    ).toBeVisible();
    expect(await screen.findByText(/PostgreSQL's own dump, while it runs/)).toBeVisible();
  });

  it("says its server didn't say how it backs up, rather than asking for ever", async () => {
    renderAt(
      "/databases/svc_db",
      api([aDatabase()], {
        backups: {
          previewBackup: () => {
            throw new ConnectError("web-1 isn't connected", Code.FailedPrecondition);
          },
        },
      }),
    );
    expect(await screen.findByText("Its server didn't say")).toBeVisible();
    expect(screen.queryByText("Asking its server")).toBeNull();
  });

  it("says when the last backup failed, rather than when the last whole one ran", async () => {
    const db = aDatabase({
      latestBackup: {
        id: "bkp_9",
        state: BackupState.FAILED,
        error: "The disk is full.",
        startedAt: timestampFromDate(new Date(now - 60_000)),
      },
    });
    renderAt("/databases", api([db]));
    const table = await screen.findByRole("table", { name: "Databases" });
    expect(within(table).getAllByRole("row")[1]).toHaveTextContent("Not scheduled · the last failed, 1 min ago");
    expect(screen.getByRole("region", { name: "Backups" })).toHaveTextContent("which failed: The disk is full.");
  });

  it("says there's nothing to back up when its data isn't in a volume", async () => {
    renderAt("/databases/svc_cache", api([cache()]));
    expect(await screen.findByText(/Its data isn't in a volume/)).toBeVisible();
    expect(screen.getByRole("link", { name: "Give it a volume" })).toHaveAttribute("href", "/apps/svc_cache/settings");
    expect(screen.queryByRole("button", { name: "Back up now" })).toBeNull();
    expect(screen.getByText("In memory, with 15 keys")).toBeVisible();
    expect(screen.queryByRole("link", { name: /Users/ })).toBeNull();
  });

  it("says when there's no such database", async () => {
    renderAt("/databases/svc_gone", api([aDatabase()]));
    expect(await screen.findByRole("heading", { level: 2, name: "No database with this ID" })).toBeVisible();
  });
});

describe("what's a database", () => {
  it("reads the official images as the control plane does", () => {
    expect(engineOfImage("postgres:17.2-alpine")).toBe(DatabaseEngine.POSTGRESQL);
    expect(engineOfImage("docker.io/library/mariadb:11@sha256:ab")).toBe(DatabaseEngine.MARIADB);
    expect(engineOfImage("valkey/valkey:8")).toBe(DatabaseEngine.VALKEY);
    expect(engineOfImage("mongo:8.0")).toBe(DatabaseEngine.MONGODB);
    expect(engineOfImage("bitnami/mongodb:8.0")).toBeUndefined();
    expect(engineOfImage("bitnami/postgresql:17")).toBeUndefined();
    expect(engineOfImage("registry.example.com:5000/redis")).toBeUndefined();
  });

  it("writes each connection string with the password given, and without it before", () => {
    expect(connectionURL(aDatabase({ engine: DatabaseEngine.MYSQL, port: 3306, readings: [] }), undefined, "pw")).toBe(
      "mysql://root:pw@db:3306",
    );
    expect(connectionURL(aDatabase({ readings: [] }), undefined, undefined)).toBe(
      "postgres://postgres@db:5432/postgres",
    );
    expect(connectionURL(cache(), undefined, undefined)).toBe("redis://cache:6379");
    expect(connectionURL(aDatabase({ engine: DatabaseEngine.VALKEY, port: 6379 }), undefined, "a:b")).toBe(
      "redis://:a%3Ab@db:6379",
    );
  });
});

describe("a database's backups and upgrades", () => {
  const backup = create(BackupSchema, {
    id: "bkp_7",
    environmentId: ENV,
    volume: "data",
    volumeId: "vol_data",
    serverId: SERVER,
    serverName: "hz-1",
    state: BackupState.DONE,
    onServer: true,
    method: BackupMethod.DUMP,
    database: "PostgreSQL",
    sizeBytes: 2_400_000n,
    startedAt: timestampFromDate(new Date(now - 3_600_000)),
    finishedAt: timestampFromDate(new Date(now - 3_600_000 + 4_000)),
  });
  const planned = create(ChangeSchema, {
    id: "chg_restore",
    summary: "Restore data",
    state: ChangeState.PLANNED,
    plan: { fingerprint: "abc", resources: [] },
  });

  it("lists its volume's backups, each of which restores through a plan", async () => {
    const user = userEvent.setup();
    const asked = vi.fn((req: ListBackupsRequest) => {
      void req;
      return { backups: [backup] };
    });
    const restored = vi.fn((req: RestoreBackupRequest) => {
      void req;
      return { change: planned };
    });
    const { container } = renderAt(
      "/databases/svc_db/backups",
      api([aDatabase()], {
        backups: {
          listBackups: asked,
          restoreBackup: restored,
          previewBackup: () => ({ method: BackupMethod.DUMP, database: "PostgreSQL" }),
        },
        changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    const table = await screen.findByRole("table", { name: "Backups of db, newest first" });
    expect(within(table).getAllByRole("row")[1]).toHaveTextContent("PostgreSQL dump");
    expect(asked.mock.calls.some(([req]) => req.volumeId === "vol_data")).toBe(true);
    expect(screen.getByText(/PostgreSQL's own dump, while it runs/)).toBeVisible();
    await expectAccessible(container);
    await user.click(within(table).getByRole("button", { name: "Restore" }));
    await waitFor(() =>
      expect(restored).toHaveBeenCalledWith(expect.objectContaining({ id: "bkp_7" }), expect.anything()),
    );
  });

  it("restores its newest backup from the overview", async () => {
    const user = userEvent.setup();
    const restored = vi.fn((req: RestoreBackupRequest) => {
      void req;
      return { change: planned };
    });
    const db = aDatabase();
    if (db.newestBackup) db.newestBackup.onServer = true;
    renderAt(
      "/databases/svc_db",
      api([db], {
        backups: { restoreBackup: restored },
        changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Restore the newest" }));
    await waitFor(() =>
      expect(restored).toHaveBeenCalledWith(expect.objectContaining({ id: "bkp_1" }), expect.anything()),
    );
  });

  it("offers the catalog's newer release, as a plan that backs up first", async () => {
    const user = userEvent.setup();
    const upgraded = vi.fn((req: UpgradeCatalogInstallRequest) => {
      void req;
      return { change: planned };
    });
    renderAt(
      "/databases/svc_db",
      api([aDatabase({ catalogEntry: "postgres" })], {
        catalog: {
          listCatalogEntries: () => listed([postgres]),
          listCatalogInstalls: () => ({
            installs: [
              {
                projectId: "prj_pg",
                project: "postgres",
                environmentId: ENV,
                name: "PostgreSQL",
                pin: { entry: "postgres", version: "17.11", release: 1 },
                upgrade: { version: "17.12", release: 2 },
              },
            ],
          }),
          upgradeCatalogInstall: upgraded,
        },
        changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    expect(await screen.findByText("PostgreSQL 17.12 is out")).toBeVisible();
    expect(screen.getByText(/backs up the data with PostgreSQL's dump first/)).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Upgrade to 17.12" }));
    await waitFor(() =>
      expect(upgraded).toHaveBeenCalledWith(expect.objectContaining({ id: "prj_pg" }), expect.anything()),
    );
  });

  // #771's review, M2: a release that can't be planned where it runs is no upgrade to take.
  it("says why the catalog's newer release can't be planned where it runs, with no Upgrade", async () => {
    renderAt("/databases/svc_db", unavailableUpgrade());
    // The header says why, once, and the overview offers no upgrade note beside it.
    expect(await screen.findByText(/17\.12 doesn't run on the server db is on/)).toBeVisible();
    expect(screen.queryByRole("button", { name: /Upgrade to/ })).toBeNull();
    expect(screen.queryByText("PostgreSQL 17.12 is out")).toBeNull();
  });

  it("says why on a phone, whose header has no room for it", async () => {
    onPhone();
    renderAt("/databases/svc_db", unavailableUpgrade());
    expect(await screen.findByText("PostgreSQL 17.12 is out")).toBeVisible();
    expect(screen.getByText("17.12 doesn't run on the server db is on.")).toBeVisible();
    expect(screen.queryByRole("button", { name: /Upgrade to/ })).toBeNull();
  });

  it("adds the admin tool its install left out, from its own page, as a plan", async () => {
    const user = userEvent.setup();
    const set = vi.fn((req: SetCatalogCompanionRequest) => {
      void req;
      return { change: planned };
    });
    const withTools = create(EntrySchema, {
      id: "postgres",
      name: "PostgreSQL",
      category: "databases",
      companions: [
        create(CompanionSchema, {
          service: "adminer",
          label: "Adminer",
          purpose: "Browse and edit tables in your browser",
        }),
      ],
    });
    const { container } = renderAt(
      "/databases/svc_db",
      api([aDatabase({ catalogEntry: "postgres" })], {
        catalog: {
          listCatalogEntries: () => listed([withTools]),
          getCatalogEntry: () => ({ entry: withTools }),
          listCatalogInstalls: () => ({
            installs: [
              {
                projectId: "prj_pg",
                project: "postgres",
                environmentId: ENV,
                name: "PostgreSQL",
                pin: { entry: "postgres", version: "17.11", release: 5 },
                companions: { adminer: false },
              },
            ],
          }),
          setCatalogCompanion: set,
        },
        changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    const tools = await screen.findByRole("region", { name: "Tools" });
    expect(within(tools).getByText("Browse and edit tables in your browser")).toBeVisible();
    // What's beside it goes by the tool's own name, not its service's.
    expect(screen.getByText(/beside Adminer/)).toBeVisible();
    expect(within(tools).getByText("Not installed")).toBeVisible();
    await expectAccessible(container);
    await user.click(within(tools).getByRole("button", { name: "Add Adminer" }));
    await waitFor(() =>
      expect(set).toHaveBeenCalledWith(
        expect.objectContaining({ id: "prj_pg", service: "adminer", on: true }),
        expect.anything(),
      ),
    );
  });

  it("offers no upgrade for a database an app's install brings along, which is that app's to upgrade", async () => {
    renderAt(
      "/databases/svc_db",
      api([aDatabase({ catalogEntry: "nextcloud" })], {
        catalog: {
          listCatalogEntries: () => ({
            entries: [postgres, create(EntrySchema, { id: "nextcloud", name: "Nextcloud", category: "productivity" })],
          }),
          listCatalogInstalls: () => ({
            installs: [
              {
                projectId: "prj_nc",
                project: "nextcloud",
                environmentId: ENV,
                name: "Nextcloud",
                pin: { entry: "nextcloud", version: "31.0", release: 1 },
                upgrade: { version: "32.0", release: 2 },
              },
            ],
          }),
        },
      }),
    );
    // An install's database goes by the name the person gave the install (#796).
    await screen.findByRole("heading", { level: 1, name: "nextcloud" });
    expect(screen.queryByText(/is out/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Upgrade to/ })).toBeNull();
  });

  it("says an upgrade copies its files first, when its server says it takes no dump", async () => {
    renderAt(
      "/databases/svc_db",
      api([aDatabase({ catalogEntry: "postgres" })], {
        backups: { previewBackup: () => ({ method: BackupMethod.COPY }) },
        catalog: {
          listCatalogEntries: () => listed([postgres]),
          listCatalogInstalls: () => ({
            installs: [
              {
                projectId: "prj_pg",
                project: "postgres",
                environmentId: ENV,
                name: "PostgreSQL",
                pin: { entry: "postgres", version: "17.11", release: 1 },
                upgrade: { version: "17.12", release: 2 },
              },
            ],
          }),
        },
      }),
    );
    expect(await screen.findByText(/Its plan backs up its volumes first/)).toBeVisible();
    expect(screen.queryByText(/own dump/)).toBeNull();
  });

  it("says on its Backups tab why there are none with no volume, and lists no other volume's", async () => {
    const listed = vi.fn(() => ({ backups: [] }));
    renderAt(
      "/databases/svc_cache/backups",
      api([cache()], { backups: { listBackups: listed, previewBackup: () => ({}) } }),
    );
    expect(await screen.findByText(/Its data isn't in a volume, so it goes with its container/)).toBeVisible();
    expect(listed).not.toHaveBeenCalled();
  });

  it("says each backup copies its files, on its Backups tab, when its server says it takes no dump", async () => {
    renderAt(
      "/databases/svc_db/backups",
      api([aDatabase()], {
        backups: { listBackups: () => ({ backups: [] }), previewBackup: () => ({ method: BackupMethod.COPY }) },
      }),
    );
    expect(await screen.findByText(/A copy of its files, which stops PostgreSQL a moment/)).toBeVisible();
    expect(screen.queryByText(/own dump/)).toBeNull();
  });

  it("has no backups tab when its data isn't in a volume", async () => {
    renderAt("/databases/svc_cache", api([cache()]));
    await screen.findByRole("heading", { level: 1, name: "cache" });
    const tabs = screen.getByRole("navigation", { name: "Database sections" });
    expect(within(tabs).queryByRole("link", { name: "Backups" })).toBeNull();
  });
});

describe("adding a user", () => {
  const planned = create(ChangeSchema, {
    id: "chg_user",
    summary: "Add the user orders to db, with the database orders",
    state: ChangeState.PLANNED,
    plan: { fingerprint: "abc", resources: [] },
  });

  it("asks only for a name, checked as it's typed, and plans a user with a database and a password of their own", async () => {
    const user = userEvent.setup();
    const asked = vi.fn((req: CreateDatabaseUserRequest) => {
      void req;
      return { change: planned };
    });
    renderAt(
      "/databases/svc_db/users",
      api([aDatabase()], {
        databases: {
          listDatabases: () => ({ databases: [aDatabase()] }),
          getDatabase: () => ({ database: aDatabase() }),
          createDatabaseUser: asked,
        },
        changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Add a user" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a user to db" });
    // Nothing else is asked: its database and secret are defaults, under Advanced.
    expect(within(sheet).queryByLabelText(/Secret for the password/)).not.toBeInTheDocument();
    await user.type(within(sheet).getByLabelText("User"), "Orders");
    expect(await within(sheet).findByText(/Use up to 32 lowercase letters/)).toBeVisible();
    await user.clear(within(sheet).getByLabelText("User"));
    await user.type(within(sheet).getByLabelText("User"), "orders");
    const advanced = within(sheet).getByRole("button", { name: "Advanced" });
    expect(advanced).toHaveAccessibleDescription("Database orders · secret ORDERS_DATABASE_PASSWORD");
    expect(asked).not.toHaveBeenCalled();
    // A user it has already says so, and so does the database of their name, under an Advanced that opens for it.
    await user.clear(within(sheet).getByLabelText("User"));
    await user.type(within(sheet).getByLabelText("User"), "shop");
    expect(await within(sheet).findByText("shop signs in to db already.")).toBeVisible();
    expect(within(sheet).getByText("db has a database called shop already.")).toBeVisible();
    await user.clear(within(sheet).getByLabelText("User"));
    await user.type(within(sheet).getByLabelText("User"), "orders");
    expect(within(sheet).getByLabelText(/Secret for the password/)).toHaveAttribute(
      "placeholder",
      "ORDERS_DATABASE_PASSWORD",
    );
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() =>
      expect(asked).toHaveBeenCalledWith(
        expect.objectContaining({ id: "svc_db", user: "orders", database: "", secret: "" }),
        expect.anything(),
      ),
    );
  });

  it("says that inside its container PostgreSQL asks no password, as a state with why a click away", async () => {
    const user = userEvent.setup();
    renderAt("/databases/svc_db/users", api([aDatabase()]));
    expect(
      await screen.findByText(/^Apps sign in with a password\. Inside its own container, nothing asks for one/),
    ).toBeVisible();
    expect(screen.queryByText(/trusts what runs in its container/)).toBeNull();
    await user.click(screen.getByRole("button", { name: "Why" }));
    expect(screen.getByText(/trusts what runs in its container/)).toBeVisible();
    expect(screen.getByRole("button", { name: "Hide why" })).toHaveAttribute("aria-expanded", "true");
  });

  it("says a default that's taken beside it, as it's typed, under an Advanced that opens for it", async () => {
    const user = userEvent.setup();
    renderAt(
      "/databases/svc_db/users",
      api([aDatabase()], {
        databases: { getDatabase: () => ({ database: aDatabase() }) },
        variables: {
          listVariables: () => ({
            environmentId: ENV,
            variables: [{ id: "sec_orders", name: "ORDERS_DATABASE_PASSWORD", secret: true, revision: 1n }],
          }),
        },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Add a user" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a user to db" });
    await user.type(within(sheet).getByLabelText("User"), "orders");
    await waitFor(() =>
      expect(within(sheet).getByLabelText(/Secret for the password/)).toHaveAccessibleDescription(
        /ORDERS_DATABASE_PASSWORD is a secret already/,
      ),
    );
    await user.type(within(sheet).getByLabelText(/Secret for the password/), "ORDERS_PASSWORD");
    expect(within(sheet).getByLabelText(/Secret for the password/)).not.toHaveAttribute("aria-invalid", "true");
  });

  it("copies the same as a CLI command, under Advanced", async () => {
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
    renderAt(
      "/databases/svc_db/users",
      api([aDatabase()], { databases: { getDatabase: () => ({ database: aDatabase() }) } }),
    );
    await user.click(await screen.findByRole("button", { name: "Add a user" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a user to db" });
    await user.type(within(sheet).getByLabelText("User"), "orders");
    await user.click(within(sheet).getByRole("button", { name: "Advanced" }));
    await user.click(within(sheet).getByRole("button", { name: "Copy as CLI command" }));
    expect(writeText).toHaveBeenCalledWith("dockwell databases add-user db --user orders");
  });

  it("says a refusal of one field beside it, and anything else above the buttons", async () => {
    const user = userEvent.setup();
    let reason = "invalid_secret";
    const asked = vi.fn(() => {
      const err = new ConnectError(
        reason === "invalid_secret"
          ? "there's a secret ORDERS_DATABASE_PASSWORD in this environment already"
          : "db runs on no server now",
        Code.InvalidArgument,
      );
      err.metadata.set("Dockwell-Error", reason);
      throw err;
    });
    renderAt(
      "/databases/svc_db/users",
      api([aDatabase()], { databases: { getDatabase: () => ({ database: aDatabase() }), createDatabaseUser: asked } }),
    );
    await user.click(await screen.findByRole("button", { name: "Add a user" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a user to db" });
    await user.type(within(sheet).getByLabelText("User"), "orders");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await waitFor(() =>
      expect(within(sheet).getByLabelText(/Secret for the password/)).toHaveAccessibleDescription(
        /There's a secret ORDERS_DATABASE_PASSWORD/,
      ),
    );
    expect(within(sheet).getByLabelText("User")).not.toHaveAttribute("aria-invalid", "true");
    reason = "invalid";
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    expect(await within(sheet).findByText("Db runs on no server now.")).toBeVisible();
    expect(within(sheet).getByLabelText("User")).not.toHaveAttribute("aria-invalid", "true");
  });

  it("says which secret a user Dockwell made signs in with, and which apps use it", async () => {
    const db = aDatabase();
    const reading = db.readings[0];
    if (reading) {
      reading.users.push(
        create(DatabaseAccountSchema, {
          name: "orders",
          canSignIn: true,
          databases: ["orders"],
          secret: "ORDERS_DATABASE_PASSWORD",
          usedBy: ["api"],
        }),
      );
    }
    renderAt("/databases/svc_db/users", api([db]));
    const table = await screen.findByRole("table", { name: "Users of db" });
    const row = within(table).getByText("orders", { selector: ".databases-name" }).closest("tr") as HTMLElement;
    expect(row).toHaveTextContent("ORDERS_DATABASE_PASSWORD");
    expect(row).toHaveTextContent("api");
    expect(within(table).getByText("shop", { selector: ".databases-name" }).closest("tr")).toHaveTextContent(
      "Not one of Dockwell's",
    );
  });
});

describe("changing a password", () => {
  const planned = create(ChangeSchema, {
    id: "chg_password",
    summary: "Change the password of postgres in db",
    state: ChangeState.PLANNED,
    plan: { fingerprint: "abc", resources: [] },
  });

  it("plans a new password for its first user from beside the password, with nothing to type", async () => {
    const user = userEvent.setup();
    const asked = vi.fn((req: ChangeDatabasePasswordRequest) => {
      void req;
      return { change: planned };
    });
    renderAt(
      "/databases/svc_db",
      api([aDatabase()], {
        databases: {
          listDatabases: () => ({ databases: [aDatabase()] }),
          getDatabase: () => ({ database: aDatabase() }),
          changeDatabasePassword: asked,
        },
        changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    const card = await screen.findByRole("region", { name: "Connect" });
    await user.click(within(card).getByRole("button", { name: "Change password" }));
    await waitFor(() =>
      expect(asked).toHaveBeenCalledWith(expect.objectContaining({ id: "svc_db", user: "" }), expect.anything()),
    );
    expect(await screen.findByText("Change the password of postgres in db")).toBeVisible();
  });

  it("plans one for a user Dockwell made, from their row, and offers none for one it didn't", async () => {
    const user = userEvent.setup();
    const asked = vi.fn((req: ChangeDatabasePasswordRequest) => {
      void req;
      return { change: planned };
    });
    const db = aDatabase();
    db.readings[0]?.users.push(
      create(DatabaseAccountSchema, {
        name: "orders",
        canSignIn: true,
        databases: ["orders"],
        secret: "ORDERS_DATABASE_PASSWORD",
        resourceId: "dbu_orders",
      }),
    );
    renderAt(
      "/databases/svc_db/users",
      api([db], {
        databases: {
          listDatabases: () => ({ databases: [db] }),
          getDatabase: () => ({ database: db }),
          changeDatabasePassword: asked,
        },
        changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    const table = await screen.findByRole("table", { name: "Users of db" });
    expect(within(table).getByRole("columnheader", { name: "Actions" })).toBeInTheDocument();
    // One Dockwell didn't make keeps the item, off, with why, as a phone has no hover.
    await user.click(within(table).getByRole("button", { name: "Actions for shop" }));
    const off = screen.getByRole("menuitem", { name: /Change password/ });
    expect(off).toHaveAttribute("aria-disabled", "true");
    expect(off).toHaveTextContent("Its password isn't one Dockwell keeps");
    await user.keyboard("{Escape}");
    await user.click(within(table).getByRole("button", { name: "Actions for orders" }));
    await user.click(screen.getByRole("menuitem", { name: /Change password/ }));
    await waitFor(() =>
      expect(asked).toHaveBeenCalledWith(expect.objectContaining({ id: "svc_db", user: "orders" }), expect.anything()),
    );
  });

  it("leaves Change password and Reveal in place for a viewer, off, with why", async () => {
    renderAt("/databases/svc_db", {
      ...api([aDatabase()]),
      auth: { getAuthState: () => authState({ user: { ...mira, role: Role.VIEWER } }) },
    });
    const card = await screen.findByRole("region", { name: "Connect" });
    const change = await within(card).findByRole("button", { name: "Change password" });
    await waitFor(() => expect(change).toHaveAttribute("aria-disabled", "true"));
    expect(change).toHaveAccessibleDescription(/developer or more/);
    const reveal = within(card).getByRole("button", { name: "Reveal password" });
    expect(reveal).toHaveAttribute("aria-disabled", "true");
    expect(reveal).toHaveAccessibleDescription(/developer or more/);
  });

  it("offers it on a phone too, in the user's menu", async () => {
    const user = userEvent.setup();
    onPhone();
    const asked = vi.fn((req: ChangeDatabasePasswordRequest) => {
      void req;
      return { change: planned };
    });
    const db = aDatabase();
    db.readings[0]?.users.push(
      create(DatabaseAccountSchema, {
        name: "orders",
        canSignIn: true,
        secret: "ORDERS_DATABASE_PASSWORD",
        resourceId: "dbu_orders",
      }),
    );
    renderAt(
      "/databases/svc_db/users",
      api([db], {
        databases: {
          listDatabases: () => ({ databases: [db] }),
          getDatabase: () => ({ database: db }),
          changeDatabasePassword: asked,
        },
        changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Actions for orders" }));
    await user.click(screen.getByRole("menuitem", { name: /Change password/ }));
    await waitFor(() =>
      expect(asked).toHaveBeenCalledWith(expect.objectContaining({ user: "orders" }), expect.anything()),
    );
  });
});

describe("a user's menu", () => {
  const planned = create(ChangeSchema, {
    id: "chg_user",
    summary: "Remove the database user orders",
    state: ChangeState.PLANNED,
    plan: { fingerprint: "abc", resources: [] },
  });
  const web = anApp(
    "web",
    "ghcr.io/example/web:1",
    {},
    { id: "svc_web", resource: { kind: "service", scope: ENV, name: "web" } },
  );
  const dbApp = anApp("db", "postgres:17", {}, { id: "svc_db", resource: { kind: "service", scope: ENV, name: "db" } });
  // Its first user's password is in its own secret, as the control plane says (#798), and orders is one Dockwell made.
  const withUsers = () => {
    const db = aDatabase();
    const users = db.readings[0]?.users ?? [];
    const first = users.find((u) => u.name === "postgres");
    if (first) first.secret = "POSTGRES_PASSWORD";
    users.push(
      create(DatabaseAccountSchema, {
        name: "orders",
        canSignIn: true,
        databases: ["orders"],
        secret: "ORDERS_DATABASE_PASSWORD",
        resourceId: "dbu_orders",
      }),
    );
    return db;
  };
  const menuApi = (asked: ChangeDatabasePasswordRequest[], proposals: ProposeChangeRequest[]) => {
    const db = withUsers();
    return api([db], {
      variables: { listVariables: () => ({ variables: [] }) },
      databases: {
        listDatabases: () => ({ databases: [db] }),
        getDatabase: () => ({ database: db }),
        changeDatabasePassword: (req) => {
          asked.push(req);
          return { change: planned };
        },
      },
      services: { listServices: () => ({ services: [dbApp, web] }) },
      changes: {
        proposeChange: (req) => {
          proposals.push(req);
          return { change: planned };
        },
        getChange: () => ({ change: planned }),
        watchChange: feed<WatchChangeResponse>().stream,
        discardChange: () => ({}),
      },
    });
  };
  const open = async (user: ReturnType<typeof userEvent.setup>, who: string) => {
    const table = await screen.findByRole("table", { name: "Users of db" });
    await user.click(within(table).getByRole("button", { name: `Actions for ${who}` }));
  };

  it("says Connect's secret for its first user, and plans its new password from its row", async () => {
    const user = userEvent.setup();
    const asked: ChangeDatabasePasswordRequest[] = [];
    renderAt("/databases/svc_db/users", menuApi(asked, []));
    const table = await screen.findByRole("table", { name: "Users of db" });
    const row = within(table).getByText("postgres", { selector: ".databases-name" }).closest("tr") as HTMLElement;
    expect(row).toHaveTextContent("POSTGRES_PASSWORD");
    expect(row).not.toHaveTextContent("Not one of Dockwell's");
    await open(user, "postgres");
    await user.click(screen.getByRole("menuitem", { name: /Change password/ }));
    // Its first user is the request's empty user, as Connect's own Change password asks.
    await waitFor(() => expect(asked).toEqual([expect.objectContaining({ id: "svc_db", user: "" })]));
  });

  it("gives a user to an app, with this database and the user chosen already, but not one who can do anything", async () => {
    const user = userEvent.setup();
    renderAt("/databases/svc_db/users", menuApi([], []));
    await open(user, "postgres");
    const off = screen.getByRole("menuitem", { name: /Use in an app/ });
    expect(off).toHaveAttribute("aria-disabled", "true");
    expect(off).toHaveTextContent("One who can do anything isn't an app's. Add a user for it");
    await user.keyboard("{Escape}");
    await open(user, "shop");
    await user.click(screen.getByRole("menuitem", { name: /Use in an app/ }));
    const pick = await screen.findByRole("dialog", { name: "Use shop in an app" });
    // An app is what doesn't run a database itself.
    const apps = within(pick).getByLabelText("App");
    expect(
      within(apps)
        .getAllByRole("option")
        .map((o) => o.textContent),
    ).toEqual(["web"]);
    await user.click(within(pick).getByRole("button", { name: "Continue" }));
    const connect = await screen.findByRole("dialog", { name: "Connect web to a database" });
    expect(await within(connect).findByLabelText("Database server")).toHaveValue("svc_db");
  });

  it("removes a user Dockwell made through a plan, and keeps Remove off, with why, for one it didn't", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    renderAt("/databases/svc_db/users", menuApi([], proposals));
    await open(user, "shop");
    const off = screen.getByRole("menuitem", { name: /Remove/ });
    expect(off).toHaveAttribute("aria-disabled", "true");
    expect(off).toHaveTextContent("Dockwell didn't make shop, so it doesn't remove them");
    await user.keyboard("{Escape}");
    await open(user, "orders");
    const remove = screen.getByRole("menuitem", { name: /Remove/ });
    expect(remove).not.toHaveAttribute("aria-disabled", "true");
    await user.click(remove);
    await waitFor(() => expect(proposals).toHaveLength(1));
    expect(proposals[0]?.summary).toBe("Remove the database user orders");
    expect(proposals[0]?.edits.map((e) => [e.resource?.kind, e.resource?.scope, e.resource?.name, e.delete])).toEqual([
      ["database.user", ENV, "orders", true],
    ]);
  });
});

describe("external access", () => {
  // A plan with something in it, and the note that what reaches it is unencrypted.
  const planned = webPlanned();
  planned.plan?.notes.push(
    create(PlanNoteSchema, { reason: "unencrypted", resource: { kind: "service", scope: ENV, name: "db" } }),
  );
  const externalApi = (db: Database, asked: SetDatabaseExternalAccessRequest[]) =>
    api([db], {
      databases: {
        listDatabases: () => ({ databases: [db] }),
        getDatabase: () => ({ database: db }),
        setDatabaseExternalAccess: (req) => {
          asked.push(req);
          return { change: planned };
        },
      },
      auth: {
        getAuthState: () => authState(),
        listSessions: () => ({ sessions: [{ id: "ses_1", current: true, address: "203.0.113.7" }] }),
      },
      changes: {
        getChange: () => ({ change: planned }),
        watchChange: feed<WatchChangeResponse>().stream,
        discardChange: () => ({}),
      },
    });

  it("lets in your own address first, refuses none at all, and plans it with the tunnel a step away", async () => {
    const user = userEvent.setup();
    const asked: SetDatabaseExternalAccessRequest[] = [];
    renderAt("/databases/svc_db", externalApi(aDatabase(), asked));
    const panel = await screen.findByRole("region", { name: "External access" });
    const toggle = within(panel).getByRole("switch", { name: "Let addresses in" });
    expect(toggle).not.toBeChecked();
    expect(panel).toHaveTextContent("Off. Private connections still work");
    await user.click(toggle);
    const allow = await within(panel).findByRole("textbox", { name: "Allow from" });
    await waitFor(() => expect(allow).toHaveValue("203.0.113.7"));
    expect(allow).toHaveAccessibleDescription("Port 5432 then answers these addresses alone");
    // Never anywhere: with nothing listed, it says so at the field, and plans nothing.
    await user.clear(allow);
    await user.click(within(panel).getByRole("button", { name: /Review plan/ }));
    expect(allow).toHaveAccessibleDescription(/Name an address or a range to let in/);
    expect(asked).toHaveLength(0);
    await user.type(allow, "203.0.113.7, 198.51.100.0/24");
    await user.click(within(panel).getByRole("button", { name: /Review plan/ }));
    await waitFor(() =>
      expect(asked).toEqual([
        expect.objectContaining({ id: "svc_db", allowFrom: ["203.0.113.7", "198.51.100.0/24"], off: false }),
      ]),
    );
    // The plan says it's unencrypted, with the tunnel one step away: it closes the plan and opens it.
    const note = await screen.findByText(/The connection to db isn't encrypted/);
    const sheet = note.closest("[role=dialog]") as HTMLElement;
    await user.click(within(sheet).getByRole("button", { name: "Use an SSH tunnel" }));
    await waitFor(() => expect(screen.queryByText(/The connection to db isn't encrypted/)).toBeNull());
    expect(within(panel).getByRole("button", { name: "Use an SSH tunnel" })).toHaveAttribute("aria-expanded", "true");
  });

  it("says where it's open, and takes all of it away in one plan", async () => {
    const user = userEvent.setup();
    const asked: SetDatabaseExternalAccessRequest[] = [];
    const db = aDatabase();
    db.externalAccess = { $typeName: "dockwell.v1.DatabaseExternalAccess", port: 5432, allowFrom: ["203.0.113.0/24"] };
    renderAt("/databases/svc_db", externalApi(db, asked));
    const panel = await screen.findByRole("region", { name: "External access" });
    expect(panel).toHaveTextContent("On port 5432, from 203.0.113.0/24");
    expect(panel).toHaveTextContent("Unencrypted over the network");
    await user.click(within(panel).getByRole("switch", { name: "Let addresses in" }));
    await waitFor(() => expect(asked).toEqual([expect.objectContaining({ id: "svc_db", off: true })]));
    // The tunnel forwards the port it publishes, which answers on the server's own address too,
    // to one beside the engine's own on your side, as your computer may have a database on that.
    await user.click(within(panel).getByRole("button", { name: "Use an SSH tunnel" }));
    expect(within(panel).getByText(/^ssh -N -L 15432:127\.0\.0\.1:5432 /)).toBeVisible();
    expect(within(panel).getByText("Then connect to 127.0.0.1:15432")).toBeVisible();
  });

  it("says where it stands below admin, in one line, with no switch to try (#849's M1)", async () => {
    const db = aDatabase();
    renderAt("/databases/svc_db", {
      ...externalApi(db, []),
      auth: {
        getAuthState: () => authState({ user: { ...mira, role: Role.DEVELOPER } }),
        listSessions: () => ({ sessions: [] }),
      },
    });
    const panel = await screen.findByRole("region", { name: "External access" });
    expect(await within(panel).findByText("Off. An admin can turn it on")).toBeVisible();
    expect(within(panel).queryByRole("switch")).toBeNull();
    // The tunnel is the way in that's theirs.
    expect(within(panel).getByRole("button", { name: "Use an SSH tunnel" })).toBeVisible();
  });
});

describe("deleting a database", () => {
  const withUser = () => {
    const db = aDatabase();
    const users = db.readings[0]?.users ?? [];
    const shop = users.find((u) => u.name === "shop");
    if (shop) shop.resourceId = "dbu_shop";
    return db;
  };
  const shopUser = create(ResourceSchema, {
    id: "dbu_shop",
    resource: { kind: "database.user", scope: ENV, name: "shop" },
  });
  const service = anApp(
    "db",
    "postgres:17",
    {},
    { id: "svc_db", resource: { kind: "service", scope: ENV, name: "db" } },
  );

  function deleting(proposals: ProposeChangeRequest[], resources?: Api["resources"]): Api {
    const base = places();
    return api([withUser()], {
      resources: resources ?? {
        listResources: (req) =>
          req.kind === "database.user" ? { resources: [shopUser] } : base.listResources(req as { kind: string }),
      },
      services: { listServices: () => ({ services: [service] }) },
      changes: {
        proposeChange: (req) => {
          proposals.push(req);
          return { change: webPlanned() };
        },
        watchChange: feed<WatchChangeResponse>().stream,
        discardChange: () => ({}),
      },
    });
  }
  const edits = (req: ProposeChangeRequest | undefined) =>
    req?.edits.map((e) => [e.resource?.kind, e.resource?.name, e.delete]) ?? [];

  it("takes the users Dockwell made in it, and keeps its volume with what's in it", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    renderAt("/databases/svc_db", deleting(proposals));
    const danger = await screen.findByRole("region", { name: "Danger zone" });
    expect(danger).toHaveTextContent("Its volume stays, with every database and user in it.");
    await user.click(within(danger).getByRole("button", { name: "Delete db" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits(proposals[0])).toEqual([
      ["database.user", "shop", true],
      ["service", "db", true],
    ]);
  });

  it("opens the same delete plan from the Databases row and reads users on selection", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    const listResources = vi.fn(deleting(proposals).resources?.listResources ?? (() => ({})));
    const view = deleting(proposals, { listResources });
    renderAt("/databases", view);
    const row = await screen.findByRole("button", { name: "Actions for db" });
    await user.click(row);
    const menu = await screen.findByRole("menu", { name: "Actions for db" });
    expect(within(menu).getByRole("menuitem", { name: "Move to a project" })).toBeVisible();
    expect(listResources.mock.calls.some(([req]) => req?.kind === "database.user")).toBe(false);
    await user.click(within(menu).getByRole("menuitem", { name: "Delete" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits(proposals[0])).toEqual([
      ["database.user", "shop", true],
      ["service", "db", true],
    ]);
  });

  it("takes its project with it when it's the last thing there, behind a switch that's on", async () => {
    const user = userEvent.setup();
    const proposals: ProposeChangeRequest[] = [];
    const project = create(ResourceSchema, { id: "prj_pg", resource: { kind: "project", scope: "org_1", name: "pg" } });
    const others = create(ResourceSchema, {
      id: "prj_1",
      resource: { kind: "project", scope: "org_1", name: "default" },
    });
    const env = create(ResourceSchema, {
      id: ENV,
      resource: { kind: "environment", scope: "prj_pg", name: "production" },
    });
    const inside: Resource[] = [
      create(ResourceSchema, { id: "svc_db", resource: { kind: "service", scope: ENV, name: "db" } }),
      shopUser,
      create(ResourceSchema, { id: "vol_data", resource: { kind: "volume", scope: ENV, name: "data" } }),
    ];
    renderAt(
      "/databases/svc_db",
      deleting(proposals, {
        listResources: (req) => ({
          resources:
            req.kind === "project"
              ? [others, project]
              : req.kind === "environment"
                ? [env]
                : req.kind === "database.user"
                  ? [shopUser]
                  : req.scope === ENV
                    ? inside
                    : [],
        }),
      }),
    );
    const danger = await screen.findByRole("region", { name: "Danger zone" });
    // Its users go with it, as the database's own delete takes them, so what else goes is the volume.
    await waitFor(() => expect(danger).toHaveTextContent("Its project pg goes too, with 1 volume."));
    await user.click(within(danger).getByRole("button", { name: "Delete db" }));
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(within(sheet).getByRole("switch", { name: "Also delete the project pg" })).toBeChecked();
    // The database by name, with its users, so one other projects' apps use is refused rather than
    // kept elsewhere (#1080); then the project, which the engine fills with the rest (ADR 0074).
    expect(proposals[0]?.edits.map((e) => [e.resource?.kind, e.resource?.name, e.delete, e.withContents])).toEqual([
      ["database.user", "shop", true, false],
      ["service", "db", true, false],
      ["project", "pg", true, true],
    ]);
  });
});

describe("how a database is backed up (#793)", () => {
  const r2 = { id: "bds_r2", name: "r2", endpoint: "https://r2.example.com", bucket: "acme-backups" };
  const nightly = {
    id: "bpl_1",
    name: "nightly",
    environmentId: ENV,
    spec: { volume: "data", every: BackupPolicy_Every.DAY, at: "02:00", keep: 7, drill: BackupPolicy_Drill.WEEKLY },
  };
  const proposing = () => {
    const edits: ProposeChangeRequest["edits"][] = [];
    const changes = {
      proposeChange: (req: ProposeChangeRequest) => {
        edits.push(req.edits);
        return { change: webPlanned() };
      },
      watchChange: feed<WatchChangeResponse>().stream,
      discardChange: () => ({}),
    };
    return { edits, changes };
  };

  it("says a database has no schedule, and Back up daily plans one, sent to the storage there is", async () => {
    const user = userEvent.setup();
    const { edits, changes } = proposing();
    renderAt(
      "/databases/svc_db/backups",
      api([aDatabase()], {
        backups: {
          listBackups: () => ({ backups: [] }),
          listBackupPolicies: () => ({ policies: [] }),
          listBackupDestinations: () => ({ destinations: [r2] }),
          previewBackup: () => ({ method: BackupMethod.DUMP, database: "PostgreSQL" }),
        },
        changes,
      }),
    );
    const panel = await screen.findByRole("region", { name: "How it's backed up" });
    await waitFor(() => expect(panel).toHaveTextContent("Not backed up on a schedule"));
    await user.click(within(panel).getByRole("button", { name: "Back up daily" }));
    await waitFor(() => expect(edits).toHaveLength(1));
    expect(edits[0]?.[0]).toMatchObject({
      resource: { kind: "backup.policy", scope: ENV, name: "data-daily" },
      spec: {
        kind: {
          value: {
            volume: "data",
            every: BackupPolicy_Every.DAY,
            at: "03:00",
            keep: 7,
            drill: BackupPolicy_Drill.WEEKLY,
            destination: "r2",
          },
        },
      },
    });
  });

  it("warns of a schedule kept on the server alone, with Add storage, and changes the schedule as it is", async () => {
    const user = userEvent.setup();
    const { edits, changes } = proposing();
    renderAt(
      "/databases/svc_db/backups",
      api([aDatabase()], {
        backups: {
          listBackups: () => ({ backups: [] }),
          listBackupPolicies: () => ({ policies: [nightly] }),
          listBackupDestinations: () => ({ destinations: [] }),
          previewBackup: () => ({ method: BackupMethod.DUMP, database: "PostgreSQL" }),
        },
        changes,
      }),
    );
    const panel = await screen.findByRole("region", { name: "How it's backed up" });
    await waitFor(() => expect(panel).toHaveTextContent("Kept only on the server, unencrypted"));
    await user.click(within(panel).getByRole("button", { name: "Add storage" }));
    expect(await screen.findByRole("dialog", { name: "Add a connection" })).toBeVisible();
    await user.click(
      within(screen.getByRole("dialog", { name: "Add a connection" })).getByRole("button", { name: "Cancel" }),
    );

    await user.click(within(panel).getByRole("button", { name: "Edit schedule" }));
    const sheet = await screen.findByRole("dialog", { name: "Change the schedule" });
    const keep = within(sheet).getByRole("textbox", { name: "Backups to keep" });
    expect(keep).toHaveValue("7");
    expect(within(sheet).getByRole("textbox", { name: "At" })).toHaveValue("02:00");
    await user.clear(keep);
    await user.type(keep, "14");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(edits).toHaveLength(1));
    expect(edits[0]?.[0]).toMatchObject({
      resource: { kind: "backup.policy", scope: ENV, name: "nightly" },
      spec: { kind: { value: { volume: "data", at: "02:00", keep: 14 } } },
    });
  });

  it("offers Back up daily on each database in the list that has no schedule", async () => {
    const user = userEvent.setup();
    const { edits, changes } = proposing();
    renderAt(
      "/databases",
      api([aDatabase()], {
        backups: {
          listBackupPolicies: () => ({ policies: [] }),
          listBackupDestinations: () => ({ destinations: [] }),
        },
        changes,
      }),
    );
    const table = await screen.findByRole("table", { name: "Databases" });
    const row = within(table).getAllByRole("row")[1] as HTMLElement;
    await waitFor(() => expect(row).toHaveTextContent("Not scheduled"));
    await user.click(within(row).getByRole("button", { name: "Back up daily" }));
    await waitFor(() => expect(edits).toHaveLength(1));
    expect(edits[0]?.[0]).toMatchObject({
      resource: { name: "data-daily" },
      spec: { kind: { value: { destination: "" } } },
    });
    // The Backups card keeps one clean key/value list without repeating the table row's schedule action.
    const backups = screen.getByRole("region", { name: "Backups" });
    expect(within(backups).getByText("Database", { selector: "dt" })).toBeVisible();
    expect(within(backups).queryByRole("button", { name: /Back (it|them|up) daily/ })).toBeNull();
  });

  it("shows a short muted state when a database couldn't be read, and a dash when nothing runs beside it", async () => {
    const unread = aDatabase({
      beside: [],
      newestBackup: undefined,
      readings: [
        {
          serverId: SERVER,
          serverName: "hz-1",
          unread:
            "MySQL refused Dockwell's sign-in with what its environment holds. Dockwell signs in as its image does, with MYSQL_ROOT_PASSWORD",
        },
      ],
    });
    renderAt("/databases", api([unread]));
    const table = await screen.findByRole("table", { name: "Databases" });
    const row = within(table).getAllByRole("row")[1] as HTMLElement;
    const cells = within(row).getAllByRole("cell");
    expect(cells[2]).toHaveTextContent("—");
    expect(cells[3]).toHaveTextContent("Sign-in refused");
    expect(cells[5]).toHaveTextContent("—");
    expect(cells[5]).not.toHaveTextContent("Nothing");
  });

  it("offers Back up daily in the Backups card on a phone, where the table isn't shown", async () => {
    onPhone();
    const user = userEvent.setup();
    const { edits, changes } = proposing();
    renderAt(
      "/databases",
      api([aDatabase({ newestBackup: undefined })], {
        backups: {
          listBackupPolicies: () => ({ policies: [] }),
          listBackupDestinations: () => ({ destinations: [] }),
        },
        changes,
      }),
    );
    const backups = await screen.findByRole("region", { name: "Backups" });
    await user.click(within(backups).getByRole("button", { name: "Back up daily" }));
    await waitFor(() => expect(edits).toHaveLength(1));
  });

  it("offers Back up daily inline on the database overview when it has no schedule", async () => {
    const user = userEvent.setup();
    const { edits, changes } = proposing();
    renderAt(
      "/databases/svc_db",
      api([aDatabase({ newestBackup: undefined })], {
        backups: {
          listBackupPolicies: () => ({ policies: [] }),
          listBackupDestinations: () => ({ destinations: [r2] }),
        },
        changes,
      }),
    );
    const backups = await screen.findByRole("region", { name: "Backups" });
    await user.click(within(backups).getByRole("button", { name: "Back up daily" }));
    await waitFor(() => expect(edits).toHaveLength(1));
    expect(edits[0]?.[0]).toMatchObject({
      resource: { kind: "backup.policy", scope: ENV, name: "data-daily" },
      spec: { kind: { value: { destination: "r2" } } },
    });
  });

  it("offers Open console on the database page and in its row menu", async () => {
    const user = userEvent.setup();
    const db = aDatabase({
      readings: [
        {
          serverId: SERVER,
          serverName: "hz-1",
          container: "default-db-1",
          version: "17.2",
          user: "postgres",
          sizeBytes: 9_400_000n,
          connections: 2n,
          maxConnections: 100n,
        },
      ],
    });
    const { router } = renderAt("/databases/svc_db", api([db]));
    const consoleLink = await screen.findByRole("link", { name: "Open console" });
    expect(consoleLink).toHaveAttribute("href", expect.stringContaining(`/servers/${SERVER}/terminal`));
    expect(consoleLink).toHaveAttribute("href", expect.stringContaining("container=default-db-1"));
    expect(consoleLink).toHaveAttribute("href", expect.stringContaining("console=true"));

    await router.navigate({ to: "/databases" });
    const table = await screen.findByRole("table", { name: "Databases" });
    await user.click(within(table).getByRole("button", { name: "Actions for db" }));
    const consoleItem = await screen.findByRole("menuitem", { name: "Open console" });
    expect(consoleItem).not.toBeDisabled();
    await user.click(consoleItem);
    await waitFor(() => {
      expect(router.state.location.pathname).toBe(`/servers/${SERVER}/terminal`);
      expect(router.state.location.search).toMatchObject({ container: "default-db-1", console: true });
    });
  });

  it("offers Back up now and Copy connection string (with step-up and conditional external URL) in the row menu", async () => {
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
    const dbNoExternal = aDatabase({ id: "svc_db", externalAccess: undefined });
    const dbExternal = aDatabase({
      id: "svc_ext",
      resource: { kind: "service", scope: ENV, name: "extdb" },
      host: "extdb",
      externalAccess: { port: 5432, allowFrom: ["203.0.113.7"] },
    });

    expect(externalConnectionURL(dbNoExternal, dbNoExternal.readings[0], "198.51.100.10", "pw")).toBe("");
    expect(externalConnectionURL(dbExternal, dbExternal.readings[0], "198.51.100.10", "pw")).toBe(
      "postgres://postgres:pw@198.51.100.10:5432/shop",
    );
    expect(externalConnectionURL(dbExternal, dbExternal.readings[0], "2001:db8::1", "pw")).toBe(
      "postgres://postgres:pw@[2001:db8::1]:5432/shop",
    );

    const revealDirect = vi.fn(() => ({ value: "s3cr3t!" }));
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(
        aServer({
          id: SERVER,
          name: "hz-1",
          inventory: { osName: "Ubuntu 24.04.1 LTS", addresses: ["203.0.113.10"] },
        }),
      ),
      snapshotComplete,
    );
    renderAt(
      "/databases",
      api([dbNoExternal, dbExternal], {
        servers: { watchServers: watch.stream },
        variables: {
          listVariables: () => ({
            variables: [{ id: "var_pw", name: "POSTGRES_PASSWORD", secret: true }],
          }),
          revealSecret: revealDirect,
        },
        backups: {
          previewBackup: () => ({ method: BackupMethod.DUMP, database: "PostgreSQL", running: [] }),
        },
      }),
    );

    const table = await screen.findByRole("table", { name: "Databases" });

    // Internal-only DB has no external copy action, and Back up now opens BackUpSheet.
    await user.click(within(table).getByRole("button", { name: "Actions for db" }));
    expect(screen.queryByRole("menuitem", { name: "Copy external connection string" })).toBeNull();
    await user.click(await screen.findByRole("menuitem", { name: "Copy connection string" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("postgres://postgres:s3cr3t!@db:5432/shop"));
    expect(revealDirect).toHaveBeenCalledTimes(1);

    // Back up now opens the backup sheet for that volume.
    await user.click(within(table).getByRole("button", { name: "Actions for db" }));
    await user.click(await screen.findByRole("menuitem", { name: "Back up now" }));
    expect(await screen.findByRole("dialog")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Cancel" }));

    // External-access DB offers Copy external connection string using server address.
    await user.click(within(table).getByRole("button", { name: "Actions for extdb" }));
    await user.click(await screen.findByRole("menuitem", { name: "Copy external connection string" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("postgres://postgres:s3cr3t!@203.0.113.10:5432/shop"));

    // If reveal fails, nothing is copied.
    writeText.mockClear();
    revealDirect.mockImplementationOnce(() => {
      throw new ConnectError("step-up cancelled", Code.PermissionDenied);
    });
    await user.click(within(table).getByRole("button", { name: "Actions for db" }));
    await user.click(await screen.findByRole("menuitem", { name: "Copy connection string" }));
    expect(await screen.findByText("Connection string wasn't copied")).toBeInTheDocument();
    expect(writeText).not.toHaveBeenCalled();
  });

  // An app on another server says where it runs, as a link to that server, and how it reaches this
  // database (ADR 0134, the review's L6).
  it.each([false, true])(
    "keeps each app's name, server and reach status in the schema list (phone: %s)",
    async (phone) => {
      if (phone) onPhone();
      const db = aDatabase({
        readings: [
          {
            serverId: SERVER,
            serverName: "hz-1",
            container: "default-db-1",
            version: "17.2",
            user: "postgres",
            databases: [
              {
                name: "blog",
                owner: "blog",
                linkedBy: ["blog"],
                linked: [
                  {
                    app: "blog",
                    environmentId: "env_shop",
                    link: "db",
                    reach: [
                      { serverId: "srv_web1", server: "web-1", rttMicros: 800 },
                      { serverId: "srv_web2", server: "web-2", problem: LinkReachProblem.NO_PATH },
                    ],
                  },
                ],
              },
            ],
          },
        ],
      });
      renderAt("/databases/svc_db/databases", {
        ...api([db]),
        services: {
          listServices: () => ({
            services: [
              anApp("blog", "nginx:alpine", {}, { resource: { kind: "service", name: "blog", scope: "env_shop" } }),
            ],
          }),
        },
      });
      expect(await screen.findByRole("link", { name: "blog" })).toHaveAttribute("href", "/apps/svc_blog");
      expect(screen.getByText("0.8 ms")).toBeVisible();
      expect(
        screen.getByText("No working path").closest(".link-reach-warning")?.querySelector(".dw-glyph"),
      ).not.toBeNull();
      expect(screen.getByRole("link", { name: "web-1" })).toHaveAttribute("href", "/servers/srv_web1");
      expect(screen.getByRole("link", { name: "web-2" })).toHaveAttribute("href", "/servers/srv_web2");
    },
  );

  it("shows the Databases tab with size, owner, connections, New database and Delete", async () => {
    const user = userEvent.setup();
    const created: { id: string; database: string; owner: string; user: string; secret: string }[] = [];
    const deleted: { id: string; database: string }[] = [];
    const db = aDatabase({
      readings: [
        {
          serverId: SERVER,
          serverName: "hz-1",
          container: "default-db-1",
          version: "17.2",
          user: "postgres",
          sizeBytes: 12_000_000n,
          connections: 5n,
          maxConnections: 100n,
          databases: [
            { name: "postgres", owner: "postgres", sizeBytes: 8_000_000n, system: true, connections: 1n },
            {
              name: "shop",
              owner: "shop",
              sizeBytes: 3_000_000n,
              connections: 3n,
              resourceId: "dbu_shop",
              resourceKind: "database.user",
              linkedBy: ["web"],
            },
            {
              name: "analytics",
              owner: "shop",
              sizeBytes: 1_000_000n,
              connections: 0n,
              resourceId: "dbl_analytics",
              resourceKind: "database.logical",
            },
            { name: "manual", owner: "postgres", sizeBytes: 512_000n, connections: 0n },
          ],
          users: [
            { name: "postgres", superuser: true, canSignIn: true },
            { name: "shop", canSignIn: true, resourceId: "dbu_shop", secret: "SHOP_DATABASE_PASSWORD" },
          ],
        },
      ],
    });

    const base = api([db]);
    const { router } = renderAt("/databases/svc_db/databases", {
      ...base,
      databases: {
        ...base.databases,
        createLogicalDatabase: (req) => {
          created.push({
            id: req.id,
            database: req.database,
            owner: req.owner,
            user: req.user,
            secret: req.secret,
          });
          return { change: webPlanned() };
        },
        deleteLogicalDatabase: (req) => {
          deleted.push({ id: req.id, database: req.database });
          return { change: webPlanned() };
        },
      },
      changes: {
        watchChange: feed<WatchChangeResponse>().stream,
        discardChange: () => ({}),
      },
    });

    const table = await screen.findByRole("table", { name: "Databases in db" });
    expect(within(table).getAllByText("shop").length).toBeGreaterThanOrEqual(2);
    expect(within(table).getByText("analytics")).toBeVisible();
    expect(within(table).getByText("web")).toBeVisible();

    // Linked database cannot be deleted.
    await user.click(within(table).getByRole("button", { name: "Actions for shop" }));
    const shopDelete = await screen.findByRole("menuitem", { name: /^Delete/ });
    expect(shopDelete).toHaveAttribute("aria-disabled", "true");
    expect(shopDelete).toHaveTextContent("Used by web. Disconnect or stop using it first");
    await user.keyboard("{Escape}");

    // Unmanaged database cannot be deleted.
    await user.click(within(table).getByRole("button", { name: "Actions for manual" }));
    expect(await screen.findByRole("menuitem", { name: /^Delete/ })).toHaveAttribute("aria-disabled", "true");
    await user.keyboard("{Escape}");

    // Managed, unlinked database can be deleted through a plan.
    await user.click(within(table).getByRole("button", { name: "Actions for analytics" }));
    const analyticsDelete = await screen.findByRole("menuitem", { name: "Delete" });
    expect(analyticsDelete).not.toHaveAttribute("aria-disabled", "true");
    await user.click(analyticsDelete);
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(deleted).toEqual([{ id: "svc_db", database: "analytics" }]);
    await user.click(screen.getByRole("button", { name: "Cancel" }));

    // Open console from a logical database row targets that specific database.
    await user.click(within(table).getByRole("button", { name: "Actions for analytics" }));
    await user.click(await screen.findByRole("menuitem", { name: "Open console" }));
    await waitFor(() => {
      expect(router.state.location.pathname).toBe(`/servers/${SERVER}/terminal`);
      expect(router.state.location.search).toMatchObject({
        container: "default-db-1",
        console: true,
        database: "analytics",
      });
    });

    // Navigate back and create a new database picking an existing owner.
    await router.navigate({ to: "/databases/$serviceId/databases", params: { serviceId: "svc_db" } });
    await user.click(await screen.findByRole("button", { name: "New database" }));
    const dialog = await screen.findByRole("dialog", { name: "New database in db" });
    await user.type(within(dialog).getByLabelText("Database"), "billing");
    await user.selectOptions(within(dialog).getByLabelText("Owner"), "shop");
    await user.click(within(dialog).getByRole("button", { name: "Review plan" }));
    await waitFor(() =>
      expect(created).toEqual([{ id: "svc_db", database: "billing", owner: "shop", user: "", secret: "" }]),
    );
  });

  it("opens Import dump, validates formats, and streams chunks before planning", async () => {
    const user = userEvent.setup({ applyAccept: false });
    const beganCalls: { id: string; database: string; filename: string; sizeBytes: bigint }[] = [];
    const plannedCalls: { id: string; importId: string }[] = [];
    const canceledCalls: { id: string; importId: string }[] = [];
    const discardedCalls: string[] = [];

    // Stub XMLHttpRequest for uploadDatabaseImportPart in jsdom.
    const sentUrls: string[] = [];
    const OrigXHR = globalThis.XMLHttpRequest;
    class FakeXHR {
      status = 200;
      responseText = "";
      upload: { onprogress?: (e: { loaded: number }) => void } = {};
      onload?: () => void;
      onerror?: () => void;
      onabort?: () => void;
      private url = "";
      open(_method: string, url: string) {
        this.url = url;
      }
      setRequestHeader() {}
      getResponseHeader() {
        return null;
      }
      abort() {
        this.onabort?.();
      }
      send(body: Blob) {
        sentUrls.push(this.url);
        this.upload.onprogress?.({ loaded: body.size });
        this.responseText = JSON.stringify({
          importId: "imp_01TESTIMPORT12345",
          offset: String(body.size),
          sizeBytes: String(body.size),
          complete: true,
        });
        queueMicrotask(() => this.onload?.());
      }
    }
    globalThis.XMLHttpRequest = FakeXHR as unknown as typeof XMLHttpRequest;

    try {
      const db = aDatabase();
      const base = api([db]);
      renderAt("/databases/svc_db/databases", {
        ...base,
        databases: {
          ...base.databases,
          beginDatabaseImport: (req) => {
            beganCalls.push({
              id: req.id,
              database: req.database,
              filename: req.filename,
              sizeBytes: req.sizeBytes,
            });
            return {
              importId: "imp_01TESTIMPORT12345",
              offset: 0n,
              partBytes: 8_388_608n,
              maxBytes: 17_179_869_184n,
              serverId: SERVER,
              format: "sql",
            };
          },
          planDatabaseImport: (req) => {
            plannedCalls.push({ id: req.id, importId: req.importId });
            return { change: webPlanned() };
          },
          cancelDatabaseImport: (req) => {
            canceledCalls.push({ id: req.id, importId: req.importId });
            return {};
          },
        },
        changes: {
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: (req) => {
            discardedCalls.push(req.id);
            return {};
          },
        },
      });

      await user.click(await screen.findByRole("button", { name: "Import dump" }));
      const dialog = await screen.findByRole("dialog", { name: "Import dump into db" });
      expect(dialog).toHaveTextContent("Admins only");
      expect(dialog).not.toHaveTextContent("Streamed in chunks");
      const fileInput = within(dialog).getByLabelText("Dump file") as HTMLInputElement;

      // Rejects unsupported file extension.
      const badFile = new File(["hello"], "notes.txt", { type: "text/plain" });
      await user.upload(fileInput, badFile);
      expect(await within(dialog).findByRole("alert")).toHaveTextContent(".sql, .sql.gz, .dump, .tar");

      // Accepts a .sql dump, streams chunk, and transitions into PlanView.
      const sqlFile = new File(["CREATE TABLE t(id int);"], "seed.sql", { type: "application/sql" });
      await user.upload(fileInput, sqlFile);
      await user.click(within(dialog).getByRole("button", { name: "Upload and review plan" }));

      const planDialog = await screen.findByRole("dialog", { name: "Review plan" });
      expect(beganCalls).toEqual([
        { id: "svc_db", database: "shop", filename: "seed.sql", sizeBytes: BigInt(sqlFile.size) },
      ]);
      expect(sentUrls).toEqual(["/v1/databases/svc_db/imports/imp_01TESTIMPORT12345?offset=0"]);
      expect(plannedCalls).toEqual([{ id: "svc_db", importId: "imp_01TESTIMPORT12345" }]);

      // L8 & M3: Closing the plan sheet while still PLANNED discards the planned change
      // and cancels the staged upload on the server.
      await user.click(within(planDialog).getByRole("button", { name: "Cancel" }));
      await waitFor(() => {
        expect(discardedCalls).toEqual([webPlanned().id]);
        expect(canceledCalls).toEqual([{ id: "svc_db", importId: "imp_01TESTIMPORT12345" }]);
      });
    } finally {
      globalThis.XMLHttpRequest = OrigXHR;
    }
  });

  it("disables external connection string copy when the server has no public address using shown server name (L4, N8)", async () => {
    const user = userEvent.setup();
    const dbExternal = aDatabase({
      id: "svc_ext_noaddr",
      resource: { kind: "service", scope: ENV, name: "extnoaddr" },
      host: "extnoaddr",
      externalAccess: { port: 5432, allowFrom: ["203.0.113.7"] },
      readings: [{ serverId: SERVER, serverName: "raw-host-id" }],
    });
    const watch = feed<WatchServersResponse>();
    watch.push(changed(aServer({ id: SERVER, name: "hz-1", inventory: { addresses: [] } })), snapshotComplete);
    renderAt("/databases", api([dbExternal], { servers: { watchServers: watch.stream } }));

    const table = await screen.findByRole("table", { name: "Databases" });
    await user.click(within(table).getByRole("button", { name: "Actions for extnoaddr" }));
    const extCopy = await screen.findByRole("menuitem", { name: /^Copy external connection string/ });
    expect(extCopy).toHaveAttribute("aria-disabled", "true");
    expect(extCopy).toHaveTextContent("No public address known for hz-1");
    expect(extCopy).not.toHaveTextContent("raw-host-id");
  });

  it("leaves an applying import alone when leaving the page (N5)", async () => {
    const user = userEvent.setup({ applyAccept: false });
    const canceledCalls: { id: string; importId: string }[] = [];
    const discardedCalls: string[] = [];
    const appliedCalls: string[] = [];

    const OrigXHR = globalThis.XMLHttpRequest;
    class FakeXHR {
      status = 200;
      responseText = "";
      upload: { onprogress?: (e: { loaded: number }) => void } = {};
      onload?: () => void;
      onerror?: () => void;
      onabort?: () => void;
      open() {}
      setRequestHeader() {}
      getResponseHeader() {
        return null;
      }
      abort() {
        this.onabort?.();
      }
      send(body: Blob) {
        this.upload.onprogress?.({ loaded: body.size });
        this.responseText = JSON.stringify({
          importId: "imp_01APPLYINGIMPORT12",
          offset: String(body.size),
          sizeBytes: String(body.size),
          complete: true,
        });
        queueMicrotask(() => this.onload?.());
      }
    }
    globalThis.XMLHttpRequest = FakeXHR as unknown as typeof XMLHttpRequest;

    try {
      const db = aDatabase();
      const base = api([db]);
      const planned = webPlanned();
      const applying = { ...planned, state: ChangeState.APPLYING };
      const { router } = renderAt("/databases/svc_db/databases", {
        ...base,
        databases: {
          ...base.databases,
          beginDatabaseImport: () => ({
            importId: "imp_01APPLYINGIMPORT12",
            offset: 0n,
            partBytes: 8_388_608n,
            maxBytes: 17_179_869_184n,
            serverId: SERVER,
            format: "sql",
          }),
          planDatabaseImport: () => ({ change: planned }),
          cancelDatabaseImport: (req) => {
            canceledCalls.push({ id: req.id, importId: req.importId });
            return {};
          },
        },
        changes: {
          watchChange: feed<WatchChangeResponse>().stream,
          applyChange: (req) => {
            appliedCalls.push(req.id);
            return { change: applying };
          },
          discardChange: (req) => {
            discardedCalls.push(req.id);
            return {};
          },
        },
      });

      await user.click(await screen.findByRole("button", { name: "Import dump" }));
      const dialog = await screen.findByRole("dialog", { name: "Import dump into db" });
      const fileInput = within(dialog).getByLabelText("Dump file") as HTMLInputElement;
      const sqlFile = new File(["CREATE TABLE t(id int);"], "seed.sql", { type: "application/sql" });
      await user.upload(fileInput, sqlFile);
      await user.click(within(dialog).getByRole("button", { name: "Upload and review plan" }));

      const planDialog = await screen.findByRole("dialog", { name: "Review plan" });
      await user.click(within(planDialog).getByRole("button", { name: /Apply plan/ }));
      await waitFor(() => expect(appliedCalls).toEqual([planned.id]));

      // Navigate away while the import is applying: sheet unmounts and must NOT cancel or discard.
      await router.navigate({ to: "/databases" });
      await waitFor(() => expect(screen.queryByRole("dialog", { name: "Review plan" })).not.toBeInTheDocument());
      expect(discardedCalls).toEqual([]);
      expect(canceledCalls).toEqual([]);
    } finally {
      globalThis.XMLHttpRequest = OrigXHR;
    }
  });

  it("offers Retry when loading a database or its backups fails", async () => {
    const user = userEvent.setup();
    let dbCalls = 0;
    const base = api([aDatabase()]);
    renderAt("/databases/svc_db", {
      ...base,
      databases: {
        ...base.databases,
        getDatabase: () => {
          dbCalls++;
          if (dbCalls === 1) throw new ConnectError("agent unavailable", Code.Unavailable);
          return { database: aDatabase() };
        },
      },
    });
    expect(await screen.findByText("Can't load this database")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("region", { name: "Connect" })).toBeVisible();
  });

  it("does not repeat a project name that matches the database title", async () => {
    const shop = aDatabase({ id: "svc_shop", resource: { kind: "service", scope: "env_shop", name: "shop" } });
    const blog = aDatabase({ id: "svc_blog", resource: { kind: "service", scope: "env_blog", name: "blog" } });
    renderAt("/databases", api([shop, blog], { resources: projectPlaces("shop", "blog") }));
    const table = await screen.findByRole("table", { name: "Databases" });
    const row = within(table).getByRole("row", { name: /shop/ });
    expect(row).not.toHaveTextContent("PostgreSQL 17.2 · shop");
    const backups = screen.getByRole("region", { name: "Backups" });
    expect(backups.querySelectorAll(".databases-fact-place")).toHaveLength(0);
  });

  it("renders Users preview as stacked phone rows instead of a desktop table on a phone", async () => {
    onPhone();
    renderAt("/databases/svc_db", api([aDatabase()]));
    const usersPanel = await screen.findByRole("region", { name: "Users" });
    expect(within(usersPanel).queryByRole("table")).toBeNull();
    expect(within(usersPanel).getAllByText("shop")[0]).toBeVisible();
    expect(within(usersPanel).getByText("Can do anything")).toBeVisible();
  });
});
