// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import {
  BuildInfoSchema,
  ChangeSchema,
  ChangeState,
  CloudProvider,
  Connection,
  type CreateJoinTicketRequest,
  DeploymentState,
  EventKind,
  FieldOp,
  GetVersionResponseSchema,
  IngressNeedKind,
  IngressState,
  JoinReach,
  JoinTicketState,
  PlanAction,
  type PlanServerLabelsRequest,
  Role,
  type Server,
  ServerInventorySchema,
  ServerService,
  ServerStrain,
  SignInMethod,
  StepUpAction,
  Surface,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { act, configure, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { expectAccessible } from "../../test/a11y";
import { anApp, places, running } from "../../test/apps";
import { authError, authState, creationOptions, mira, requestOptions, stubPasskeys } from "../../test/auth";
import { type Api, feed, onPhone, renderAt, untilAborted } from "../../test/render";
import { aServer, changed, history, sample, snapshotComplete } from "../../test/servers";
import { signingInAgain } from "../auth/signInAgain";

const GiB = 1024 ** 3;

const web1 = aServer({
  id: "srv_1",
  name: "web-1",
  controlServer: true,
  inventory: create(ServerInventorySchema, {
    osName: "Debian GNU/Linux 13",
    cpuCount: 4,
    memoryBytes: BigInt(8 * GiB),
    addresses: ["198.51.100.10", "10.0.0.10"],
  }),
  network: { provider: CloudProvider.HETZNER },
  agentBuild: create(BuildInfoSchema, { version: "0.2.1" }),
  stats: sample(23),
  history: history(20, 22, 23),
});

function web2(init: Parameters<typeof aServer>[0] = {}): Server {
  return aServer({
    id: "srv_2",
    name: "web-2",
    inventory: create(ServerInventorySchema, { osName: "Debian GNU/Linux 13", addresses: ["198.51.100.20"] }),
    stats: sample(70, 6),
    ...init,
  });
}

const shop = anApp(
  "shop",
  "ghcr.io/example/shop:1.0.0",
  {},
  {
    deployments: [
      { serverId: "srv_1", serverName: "web-1", state: DeploymentState.LIVE },
      { serverId: "srv_2", serverName: "web-2", state: DeploymentState.LIVE },
    ],
  },
);
const blog = anApp("blog", "ghost:5.96");

/** Servers, with these servers, the two apps, and an empty timeline. */
function renderServers(servers: Server[], url = "/servers", { servers: more, ...extra }: Partial<Api> = {}) {
  const watch = feed<WatchServersResponse>();
  watch.push(...servers.map(changed), snapshotComplete);
  return renderAt(url, {
    servers: { watchServers: watch.stream, ...more },
    services: { listServices: () => ({ services: [shop, blog] }) },
    resources: places(),
    health: running(shop, blog),
    events: { listEvents: () => ({ events: [] }) },
    ...extra,
  });
}

const rowOf = (name: RegExp) => screen.findByRole("row", { name });

afterEach(() => {
  vi.useRealTimers();
});

describe("Servers", () => {
  it("shows offline retirement waiters even after the fleet returns to one server", async () => {
    renderServers([web1], "/servers", {
      servers: {
        getServerMesh: () => ({
          retirements: [{ server: "removed", waitingServers: ["web-1"], awayServers: ["web-1"] }],
        }),
      },
    });
    const mesh = await screen.findByRole("region", { name: "Private network" });
    const waiter = within(mesh).getByText(/waiting for web-1 to confirm removal/);
    expect(waiter).toBeVisible();
    expect(waiter).toHaveTextContent("Down: web-1.");
  });

  it("shows the observed endpoint and both environment names in a saved mesh link", async () => {
    renderServers([web1, web2()], "/servers", {
      servers: {
        getServerMesh: () => ({
          servers: [
            {
              serverId: "srv_1",
              name: "mesh web-1",
              peers: [{ serverId: "srv_2", name: "mesh web-2", observedEndpoint: "192.0.2.20:41100", running: true }],
            },
          ],
          links: [
            {
              fromSubnet: "10.112.0.0/26",
              toSubnet: "10.112.16.0/26",
              from: { project: "Store", environment: "Production" },
              to: { project: "Orders", environment: "Preview" },
            },
          ],
        }),
      },
    });
    const mesh = within(await screen.findByRole("region", { name: "Private network" }));
    const user = userEvent.setup();
    // The pair is listed once, under the servers, with its facts a click away.
    const pair = await mesh.findByRole("button", { name: "mesh web-1 and mesh web-2" });
    const row = pair.closest("li") as HTMLElement;
    expect(within(row).getByText("Running")).toBeVisible();
    await user.click(pair);
    expect(within(row).getByText("192.0.2.20:41100")).toBeVisible();
    await user.click(mesh.getByText("Explicit links"));
    expect(mesh.getByText("Store / Production (10.112.0.0/26) ↔ Orders / Preview (10.112.16.0/26)")).toBeVisible();
  });

  it.each([
    ["older", "v0.3.9", true],
    ["current", "v0.5.0", false],
  ] as const)(
    "offers Upgrade agent for the relay that keeps a running pair only when its agent is %s (#1049's review, H1; re-check, N5)",
    async (_, version, offered) => {
      const relay = aServer({ id: "srv_relay", name: "relay-1", agentBuild: create(BuildInfoSchema, { version }) });
      const kept = (id: string, name: string) => ({
        serverId: id,
        name,
        path: "relay",
        relayServer: "relay-1",
        running: true,
        problem:
          "Keeping this pair on the relay so its other pairs stay connected. Update or reconnect the agent on relay-1",
        reason: { code: "relay_exit_blocked", server: "relay-1" },
      });
      renderServers([web1, web2({ agentBuild: create(BuildInfoSchema, { version: "v0.3.9" }) }), relay], "/servers", {
        servers: {
          getServerMesh: () => ({
            servers: [
              {
                serverId: "srv_a",
                name: "mesh-a",
                state: "running",
                address: "10.111.255.1",
                peers: [kept("srv_b", "mesh-b")],
              },
              {
                serverId: "srv_b",
                name: "mesh-b",
                state: "running",
                address: "10.111.255.2",
                peers: [kept("srv_a", "mesh-a")],
              },
            ],
          }),
        },
      });
      const mesh = within(await screen.findByRole("region", { name: "Private network" }));
      const row = (await mesh.findByRole("button", { name: "mesh-a and mesh-b" })).closest("li") as HTMLElement;
      expect(within(row).getByText("Needs attention")).toBeVisible();
      // web-2's older agent says so once the control plane's version is known, so neither case passes before it is.
      await waitFor(async () => expect((await rowOf(/^web-2/)).querySelector(".servers-table-agent")).not.toBeNull());
      if (offered) {
        expect(within(row).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
          "href",
          expect.stringContaining("srv_relay"),
        );
      } else {
        // The why line says to update or reconnect it; a current agent has nothing to upgrade.
        expect(within(row).queryByRole("link", { name: "Upgrade agent" })).toBeNull();
      }
      expect(within(row).queryByRole("button", { name: /Switch to/ })).toBeNull();
    },
  );

  it("shows every server as a tile and a row, with its numbers and what runs there", async () => {
    renderServers([web1, web2()]);

    // The summary over the list says how many, so the page's lead doesn't say it again.
    const summary = await screen.findByRole("region", { name: "Servers at a glance" });
    expect(within(summary).getByText("2 servers")).toBeVisible();
    expect(summary).toHaveClass("is-compact");
    expect(document.querySelector(".page-lead")).toBeNull();
    expect(screen.getByRole("button", { name: "web-2, Healthy, CPU 70%" })).toBeVisible();
    const table = screen.getByRole("table", { name: "Servers, sorted by name" });
    const [, first, second] = within(table).getAllByRole("row");
    expect(first).toHaveTextContent("web-1");
    expect(first).toHaveTextContent("198.51.100.10");
    expect(first).toHaveTextContent("Control server");
    expect(first).toHaveTextContent("23%");
    await waitFor(() => expect(first).toHaveTextContent("blog, shop"));
    expect(second).toHaveTextContent("70%");
    expect(second).toHaveTextContent("75%");
    expect(second).toHaveTextContent("shop");
    // A healthy fleet opens no server on its own.
    expect(screen.queryByRole("complementary")).toBeNull();
  });

  it("opens on the server that needs a look first, as the Overview names it: a degraded one before one waiting", async () => {
    // By name, the one waiting for its agent comes first; by need, the live one that can't read Docker does.
    const { router } = renderServers([
      web1,
      aServer({ id: "srv_a", name: "a-waits", connection: Connection.PENDING }),
      web2({ dockerUnreadableSince: timestampFromDate(new Date()) }),
    ]);
    await waitFor(() => expect(router.state.location.search).toEqual({ server: "srv_2" }));
  });

  it("inspects the server that needs a look, says why, and closes", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(new Date(2026, 10, 8, 9, 30));
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const lastSeenTime = timestampFromDate(new Date(2026, 10, 8, 9, 27));
    const { router } = renderServers([web1, web2({ connection: Connection.UNREACHABLE, lastSeenTime })]);

    const inspector = await screen.findByRole("complementary", { name: "web-2" });
    // Chosen once, into the URL, so it stays put as others change.
    await waitFor(() => expect(router.state.location.search).toEqual({ server: "srv_2" }));
    expect(inspector).toHaveTextContent("Downfor 3 min");
    expect(inspector).toHaveTextContent("Last heard 3 min ago.");
    expect(within(inspector).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    expect(inspector).toHaveTextContent("Public IP198.51.100.20");
    // Its numbers are from before it stopped, so none are shown.
    expect(within(inspector).queryByText("CPU")).toBeNull();
    expect(within(inspector).getByRole("link", { name: "shop" })).toHaveAttribute("href", "/apps/svc_shop");
    expect(within(inspector).getByRole("link", { name: "Open web-2" })).toHaveAttribute("href", "/servers/srv_2");

    await user.click(within(inspector).getByRole("button", { name: "Close web-2" }));
    await waitFor(() => expect(screen.queryByRole("complementary")).toBeNull());
    // Closed stays closed, through a reload, and the keyboard is back on its row.
    expect(router.state.location.search).toEqual({ closed: true });
    await waitFor(() => expect(document.activeElement).toHaveTextContent(/^web-2/));
    expect(document.activeElement?.tagName).toBe("TR");
  });

  it("keeps the inspector it opened on its own when that server recovers, or another goes wrong", async () => {
    const watch = feed<WatchServersResponse>();
    const down = web2({ connection: Connection.UNREACHABLE });
    watch.push(changed(web1), changed(down), snapshotComplete);
    renderAt("/servers", {
      servers: { watchServers: watch.stream },
      services: { listServices: () => ({ services: [shop, blog] }) },
      resources: places(),
      health: running(shop, blog),
      events: { listEvents: () => ({ events: [] }) },
    });
    await screen.findByRole("complementary", { name: "web-2" });
    // web-2 comes back, and web-1, first by name, can't read Docker.
    act(() =>
      watch.push(changed(web2()), changed(aServer({ ...web1, dockerUnreadableSince: timestampFromDate(new Date()) }))),
    );
    await screen.findByRole("button", { name: /^web-2, Healthy/ });
    expect(screen.getByRole("complementary", { name: "web-2" })).toBeVisible();
    expect(screen.queryByRole("complementary", { name: "web-1" })).toBeNull();
  });

  it("goes back through the servers chosen", async () => {
    const user = userEvent.setup();
    const { router } = renderServers([web1, web2()]);
    await user.click(await screen.findByRole("button", { name: /^web-1, / }));
    await screen.findByRole("complementary", { name: "web-1" });
    await user.click(screen.getByRole("button", { name: /^web-2, / }));
    await screen.findByRole("complementary", { name: "web-2" });
    act(() => router.history.back());
    await waitFor(() => expect(router.state.location.search).toEqual({ server: "srv_1" }));
    expect(await screen.findByRole("complementary", { name: "web-1" })).toBeVisible();
  });

  it("opens nothing on its own once closed, the URL says so", async () => {
    renderServers([web1, web2({ connection: Connection.UNREACHABLE })], "/servers?closed=true");
    await screen.findByRole("button", { name: /^web-2, Down/ });
    expect(screen.queryByRole("complementary")).toBeNull();
  });

  it("shows no numbers in the inspector once the fleet reads Unknown", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let answering = true;
    renderAt("/servers?server=srv_1", {
      services: { listServices: () => ({ services: [shop, blog] }) },
      resources: places(),
      health: running(shop, blog),
      events: { listEvents: () => ({ events: [] }) },
      servers: {
        async *watchServers(_req: unknown, ctx: { signal: AbortSignal }) {
          if (answering) {
            yield changed(web1);
            yield changed(web2());
            yield snapshotComplete;
          }
          await untilAborted(ctx.signal);
        },
      },
    });
    const inspector = await screen.findByRole("complementary", { name: "web-1" });
    await waitFor(() => expect(within(inspector).getByText("CPU")).toBeVisible());
    answering = false;
    await vi.advanceTimersByTimeAsync(35_000);
    await waitFor(() => expect(inspector.querySelector(".dw-tone-unknown")).not.toBeNull());
    expect(within(inspector).queryByText("CPU")).toBeNull();
  });

  it("draws no map for one server, wide or on a phone: its row says it all", async () => {
    const wide = renderServers([web1]);
    expect(await rowOf(/^web-1/)).toHaveTextContent("Healthy");
    expect(screen.queryByRole("region", { name: "Servers at a glance" })).toBeNull();
    wide.unmount();

    onPhone();
    renderServers([web1]);
    expect(await screen.findByRole("button", { name: /web-1/ })).toBeVisible();
    expect(screen.queryByRole("region", { name: "Servers at a glance" })).toBeNull();
  });

  it("draws the map from two servers on", async () => {
    renderServers([web1, web2()]);
    expect(await screen.findByRole("region", { name: "Servers at a glance" })).toBeVisible();
  });

  it("counts a strained server as needing a look, and says why in its row and its inspector", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(new Date(2026, 10, 8, 14, 1));
    const strainedSince = timestampFromDate(new Date(2026, 10, 8, 13, 58));
    const { router } = renderServers([web1, web2({ strainedSince, strain: ServerStrain.MEMORY })]);

    // Its badge says Degraded, so it's the one the page opens, as for any server that isn't well.
    const inspector = await screen.findByRole("complementary", { name: "web-2" });
    await waitFor(() => expect(router.state.location.search).toEqual({ server: "srv_2" }));
    expect(inspector).toHaveTextContent("Degradedfor 3 min");
    expect(inspector).toHaveTextContent("Memory above 90% since 13:58");
    expect(await rowOf(/^web-2/)).toHaveTextContent("DegradedMemory above 90%");
  });

  it("says why a server isn't well in its row, and which is the control server", async () => {
    renderServers([
      aServer({ ...web1, dockerUnreadableSince: timestampFromDate(new Date()) }),
      web2({ connection: Connection.PENDING }),
    ]);
    const first = await rowOf(/^web-1/);
    // Its state says why; what it is to the fleet is a tag of its own, apart from it.
    const status = first.querySelector(".servers-table-status") as HTMLElement;
    // Why sits on a line of its own under the state, whole, as the address sits under the name (#1049, G1).
    expect(status.querySelector(".dw-status")).toHaveTextContent(/^Degraded$/);
    expect(status.querySelector(".servers-table-note")).toHaveTextContent("Can't read Docker");
    expect(within(status).getByText("Control server")).toHaveClass("dw-tag");
    expect(await rowOf(/^web-2/)).toHaveTextContent("Waiting for its agent");
    expect((await rowOf(/^web-2/)).querySelector(".dw-tag")).toBeNull();
  });

  it("draws the inspector's history on an even clock across the agent's sampling paces", async () => {
    const past = [sample(10, 2, 1, 10_000), sample(20, 2, 1, 10_000), sample(30)];
    renderServers([aServer({ ...web1, history: past, stats: past.at(-1) })], "/servers?server=srv_1");
    const inspector = await screen.findByRole("complementary", { name: "web-1" });
    expect(within(inspector).getAllByText("Last 25 s")).toHaveLength(2);
  });

  it("pages the table as Servers-List does, and shows a server chosen past the page", async () => {
    const user = userEvent.setup();
    const many = Array.from({ length: 25 }, (_, i) =>
      aServer({
        id: `srv_${String(i).padStart(2, "0")}`,
        name: `node-${String(i).padStart(2, "0")}`,
        stats: sample(10),
      }),
    );
    renderServers(many);
    const table = await screen.findByRole("table", { name: "Servers, sorted by name" });
    await waitFor(() => expect(within(table).getAllByRole("row")).toHaveLength(21));
    expect(screen.getByText("1-20 of 25")).toBeVisible();
    await user.click(within(table).getByRole("checkbox", { name: "node-00" }));
    await user.click(screen.getByRole("button", { name: "Next" }));
    expect(within(table).getAllByRole("row")).toHaveLength(6);
    expect(screen.getByText("21-25 of 25")).toBeVisible();
    const pageCheckbox = within(table).getByRole("checkbox", { name: "Pick every server shown" });
    await user.click(pageCheckbox);
    expect(screen.getByRole("region", { name: "Picked servers" })).toHaveTextContent("6 selected");
    await user.click(pageCheckbox);
    expect(screen.getByRole("region", { name: "Picked servers" })).toHaveTextContent("1 selected");
    expect(screen.getByRole("region", { name: "Picked servers" })).toHaveTextContent("node-00");
  });

  it.each(["/servers", "/servers?server=srv_24"])(
    "keeps a row beyond the first page mounted and returns focus when closed from %s",
    async (url) => {
      const user = userEvent.setup();
      const many = Array.from({ length: 25 }, (_, i) =>
        aServer({ id: `srv_${i}`, name: `node-${String(i).padStart(2, "0")}` }),
      );
      renderServers(many, url);
      await user.click(await screen.findByRole("button", { name: /^node-24, / }));
      const inspector = await screen.findByRole("complementary", { name: "node-24" });
      const table = screen.getByRole("table", { name: "Servers, sorted by name" });
      expect(within(table).getAllByRole("row")).toHaveLength(6);

      await user.click(within(inspector).getByRole("button", { name: "Close node-24" }));
      await waitFor(() => expect(screen.queryByRole("complementary")).toBeNull());
      expect(within(table).getAllByRole("row")).toHaveLength(6);
      expect(within(table).getByRole("row", { name: /^node-24/ })).toHaveFocus();

      await user.click(screen.getByRole("button", { name: /^node-00, / }));
      await screen.findByRole("complementary", { name: "node-00" });
      expect(within(table).getAllByRole("row")).toHaveLength(21);
    },
  );

  it("names apps two projects share once, with how many", async () => {
    const db = (scope: string) =>
      anApp("db", "postgres:16", {}, { id: `svc_db_${scope}`, resource: { kind: "service", scope, name: "db" } });
    renderServers([web1], "/servers", {
      services: { listServices: () => ({ services: [db("env_a"), db("env_b"), shop] }) },
    });
    expect(await rowOf(/^web-1/)).toHaveTextContent("db ×2, shop");
  });

  it("inspects the server chosen from its tile or its row, and keeps it in the URL", async () => {
    const user = userEvent.setup();
    const asked: { kinds: EventKind[]; serverId: string }[] = [];
    const { router } = renderServers([web1, web2()], "/servers", {
      events: {
        listEvents: (req: { kinds: EventKind[]; serverId: string }) => {
          asked.push(req);
          return { events: [] };
        },
      },
    });

    await user.click(await screen.findByRole("button", { name: "web-1, Healthy, CPU 23%" }));
    const inspector = await screen.findByRole("complementary", { name: "web-1" });
    expect(router.state.location.search).toEqual({ server: "srv_1" });
    expect(inspector).toHaveTextContent("Private IP10.0.0.10");
    expect(inspector).toHaveTextContent("ProviderHetzner");
    expect(inspector).toHaveTextContent("Size4 vCPU · 8 GB");
    expect(inspector).toHaveTextContent("Agent0.2.1Control server");
    expect(within(inspector).getByText("CPU")).toBeVisible();
    expect(within(inspector).getAllByText("Last 15 s")).toHaveLength(2);
    // What happened there, not who read its files.
    await waitFor(() =>
      expect(asked).toContainEqual(
        expect.objectContaining({
          serverId: "srv_1",
          kinds: [EventKind.CHANGE, EventKind.SERVER, EventKind.HEALTH, EventKind.BACKUP],
        }),
      ),
    );

    const table = screen.getByRole("table", { name: "Servers, sorted by name" });
    await user.click(within(table).getByText("web-2"));
    expect(await screen.findByRole("complementary", { name: "web-2" })).toBeVisible();
    expect(router.state.location.search).toEqual({ server: "srv_2" });
  });

  it("opens the server the URL names", async () => {
    renderServers([web1, web2()], "/servers?server=srv_2");
    expect(await screen.findByRole("complementary", { name: "web-2" })).toBeVisible();
  });

  describe("adding a server", () => {
    const release = {
      updates: {
        getServerUpdates: () => ({
          dockwell: { controlPlane: "0.2.1", releases: "https://github.com/Dockwell/dockwell/releases" },
        }),
      },
    };
    const inAnHour = () => timestampFromDate(new Date(Date.now() + 3_600_000));
    /** The servers API with a ticket maker that wants a passkey, and a ticket that reads as these states in turn. */
    function tickets(
      reach: JoinReach,
      states: { state?: JoinTicketState; serverId?: string; serverName?: string }[],
      expireTime = inAnHour(),
    ) {
      const made: CreateJoinTicketRequest[] = [];
      const revoked: string[] = [];
      const ticket = {
        id: "jtk_1",
        state: JoinTicketState.WAITING,
        expireTime,
        addresses: [{ url: "https://203.0.113.7:7443", reach }],
      };
      let read = 0;
      // Each ticket made has an ID of its own, from jtk_1.
      let minted = 0;
      return {
        made,
        revoked,
        servers: {
          createJoinTicket: (req: CreateJoinTicketRequest) => {
            made.push(req);
            if (!req.proof) throw authError(Code.PermissionDenied, "needs_step_up", "this needs your passkey just now");
            minted++;
            const labels = Object.fromEntries(req.labels.map((l) => l.split(":") as [string, string]));
            return { ticket: { ...ticket, id: `jtk_${minted}`, labels }, value: `TICKET${minted > 1 ? minted : ""}` };
          },
          getJoinTicket: () => ({ ticket: { ...ticket, ...states[Math.min(read++, states.length - 1)] } }),
          revokeJoinTicket: (req: { id: string }) => {
            revoked.push(req.id);
            return { ticket: { ...ticket, id: req.id, state: JoinTicketState.EXPIRED } };
          },
        },
      };
    }
    const passkey = (steps: StepUpAction[]) => ({
      auth: {
        beginStepUp: (req: { action: StepUpAction }) => {
          steps.push(req.action);
          return { ceremonyId: "cer_1", optionsJson: JSON.stringify({ challenge: "AAAA", allowCredentials: [] }) };
        },
        finishStepUp: () => ({ proof: "proof-1" }),
      },
    });

    it("makes the command with a passkey, then says when the server joins, with the way to it", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const steps: StepUpAction[] = [];
      const api = tickets(JoinReach.ANYWHERE, [
        {},
        { state: JoinTicketState.JOINED, serverId: "srv_3", serverName: "web-3" },
      ]);
      renderServers([web1, web2()], "/servers", { ...release, ...passkey(steps), servers: api.servers });

      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(sheet).toHaveTextContent("Nothing on web-1 changes.");
      expect(sheet).not.toHaveTextContent("dockwell token create");

      expect(
        await within(sheet).findByText(
          "curl -fsSL https://github.com/Dockwell/dockwell/releases/download/v0.2.1/install.sh | sudo sh -s -- --version 0.2.1 --join TICKET",
        ),
      ).toBeVisible();
      expect(steps).toEqual([StepUpAction.ADD_SERVER]);
      expect(api.made.map((r) => r.proof)).toEqual(["", "proof-1"]);
      expect(sheet).toHaveTextContent("Waiting for the server to join");
      expect(sheet).toHaveTextContent("Works once · expires in 59 min");
      expect(sheet).toHaveTextContent("It reaches web-1 at 203.0.113.7:7443.");
      expect(within(sheet).queryByRole("button", { name: "Set public address" })).toBeNull();

      expect(await within(sheet).findByText("web-3 joined, starting its agent", {}, { timeout: 5000 })).toBeVisible();
      expect(within(sheet).getByRole("link", { name: "Open web-3" })).toHaveAttribute("href", "/servers/srv_3");
      expect(sheet).not.toHaveTextContent("TICKET");
      await expectAccessible(sheet);
    });

    it("offers a server that joined for the fleet domains it can serve, in one plan (ADR 0145)", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [
        {},
        { state: JoinTicketState.JOINED, serverId: "srv_3", serverName: "web-3" },
      ]);
      const planIngressJoin = vi.fn((_req: { serverId: string }) => ({
        change: create(ChangeSchema, { id: "chg_join", summary: "Add web-3 to 2 domains", state: ChangeState.PLANNED }),
        domains: [{ domain: "shop.example.com", added: true }],
      }));
      const web3 = web2({ id: "srv_3", name: "web-3", connection: Connection.CONNECTED });
      renderServers([web1, web2(), web3], "/servers", {
        ...release,
        ...passkey([]),
        servers: api.servers,
        domains: {
          listIngress: () => ({
            servers: [
              {
                serverId: "srv_3",
                name: "web-3",
                state: IngressState.NOT_INGRESS,
                offered: 2,
                need: { kind: IngressNeedKind.ADD },
              },
            ],
          }),
          planIngressJoin,
        },
      });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(await within(sheet).findByText("web-3 can serve 2 domains", {}, { timeout: 5000 })).toBeVisible();
      await user.click(within(sheet).getByRole("button", { name: "Add to 2 domains" }));
      await waitFor(() => expect(planIngressJoin).toHaveBeenCalledTimes(1));
      expect(planIngressJoin.mock.calls[0]?.[0]).toMatchObject({ serverId: "srv_3" });
    });

    describe("with no passkey for this address (#869)", () => {
      /**
       * Signed in at a domain, by method, holding no passkey made there: a step-up is
       * refused until one is added. fresh says whether the sign-in was within the 10
       * minutes, so the control plane begins adding one with no step-up; lapses says it
       * runs out before the new passkey is saved; failsOnce, that the first save is
       * refused. codes says whether code sign-in is on for them, and signOutFails that
       * signing out can't reach the control plane. calls keeps what was asked, in order.
       */
      function codeSignIn(
        calls: string[],
        {
          fresh = true,
          lapses = false,
          failsOnce = false,
          codes = true,
          signOutFails = false,
          method = SignInMethod.AUTHENTICATOR_CODE,
          locked = false,
          recoveryCodesLeft = 0,
          renewalsFail = 0,
          startedAgo = undefined as number | undefined,
        } = {},
      ) {
        let renewalFailures = 0;
        let added = false;
        let signedIn = true;
        let ceremonies = 0;
        let failed = false;
        return {
          auth: {
            getAuthState: () =>
              authState(
                signedIn
                  ? {
                      rpId: "panel.example.com",
                      signInMethod: method,
                      recoverCommand: "sudo dockwell recover --user mira@acme.dev",
                    }
                  : { user: undefined, rpId: "panel.example.com" },
              ),
            getTotp: () => ({
              totp: {
                enabled: codes,
                recoveryCodesLeft,
                ...(locked ? { lockTime: timestampFromDate(new Date(Date.now() - 60_000)) } : {}),
              },
            }),
            // This session, which began startedAgo, as the control plane says it; none said where it's unset.
            listSessions: () => {
              if (startedAgo === undefined) throw authError(Code.Unavailable, "unavailable");
              return {
                sessions: [
                  { id: "ses_1", current: true, createTime: timestampFromDate(new Date(Date.now() - startedAgo)) },
                ],
              };
            },
            beginStepUp: () => {
              calls.push("beginStepUp");
              if (!added) {
                throw authError(
                  Code.FailedPrecondition,
                  "no_passkey_here",
                  "confirming this needs a passkey for this address",
                );
              }
              return { ceremonyId: "cer_2", optionsJson: requestOptions };
            },
            finishStepUp: () => ({ proof: "proof-1" }),
            beginAddPasskey: (req: { proof: string }) => {
              calls.push(`beginAddPasskey ${req.proof || "with no proof"}`);
              if (!fresh) throw authError(Code.FailedPrecondition, "needs_fresh_sign_in");
              if (ceremonies > 0 && renewalFailures < renewalsFail) {
                renewalFailures++;
                throw authError(Code.Unavailable, "unavailable");
              }
              ceremonies++;
              return { ceremonyId: `cer_${ceremonies}`, optionsJson: creationOptions };
            },
            finishAddPasskey: (req: { ceremonyId: string }) => {
              calls.push(`finishAddPasskey ${req.ceremonyId}`);
              if (lapses) throw authError(Code.FailedPrecondition, "needs_fresh_sign_in");
              if (failsOnce && !failed) {
                failed = true;
                throw authError(Code.Unauthenticated, "passkey_rejected");
              }
              added = true;
              return {};
            },
            // Theirs, made through the SSH tunnel, and one here flagged as copied, which works nowhere.
            listPasskeys: () => ({
              passkeys: [
                { id: "pky_1", name: "Old laptop", rpId: "localhost" },
                { id: "pky_2", name: "Copied key", rpId: "panel.example.com" },
              ],
            }),
            signOut: () => {
              calls.push("signOut");
              if (signOutFails) throw authError(Code.Unavailable, "unavailable");
              signedIn = false;
              return {};
            },
            signInWithCode: (req: { email: string }) => {
              calls.push(`signInWithCode ${req.email}`);
              signedIn = true;
              return {};
            },
          },
        };
      }

      it("adds one within the 10 minutes, then shows the command it was asked for", async () => {
        const { create: made, get } = stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", { ...release, ...codeSignIn(calls), servers: api.servers });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        expect(offer).toHaveTextContent("panel.example.com");
        expect(offer).toHaveTextContent("Your passkeys work only on the address they were made on.");
        expect(await within(offer).findByText("localhost")).toBeVisible();
        expect(offer).toHaveTextContent("Old laptop · localhost");
        // The address once (#869's review, L2), and no passkey here listed as if it worked (L3).
        expect(within(offer).getAllByText("panel.example.com")).toHaveLength(1);
        expect(offer).not.toHaveTextContent("Copied key");
        await expectAccessible(offer);
        await user.click(within(offer).getByRole("button", { name: "Add a passkey for this address" }));

        const sheet = await screen.findByRole("dialog", { name: "Add a server" });
        expect(await within(sheet).findByText(/--join TICKET$/)).toBeVisible();
        expect(screen.queryByRole("dialog", { name: "No passkey for this address" })).toBeNull();
        // Added with no step-up, as the sign-in just now confirms it, then the step-up it was for goes on.
        expect(calls).toEqual([
          "beginStepUp",
          "beginAddPasskey with no proof",
          "finishAddPasskey cer_1",
          "beginStepUp",
        ]);
        expect(made).toHaveBeenCalledOnce();
        expect(get).toHaveBeenCalledOnce();
        expect(api.made.map((r) => r.proof)).toEqual(["", "proof-1"]);
      });

      it("signs in again with the code past the 10 minutes, and comes back here", async () => {
        stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        const { router } = renderServers([web1, web2()], "/servers?server=srv_2", {
          ...release,
          ...codeSignIn(calls, { fresh: false }),
          servers: api.servers,
        });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        expect(offer).toHaveTextContent("Adding one here takes a sign-in from the last 10 minutes.");
        expect(within(offer).queryByRole("button", { name: "Add a passkey for this address" })).toBeNull();
        await user.click(within(offer).getByRole("button", { name: "Sign in again with your code" }));

        // The sign-in screen opens on the code form, with their email in it.
        await screen.findByRole("heading", { level: 1, name: "Sign in to Dockwell" });
        expect(screen.getByLabelText("Email")).toHaveValue("mira@acme.dev");
        expect(screen.getByLabelText("Code")).toHaveFocus();
        await user.type(screen.getByLabelText("Code"), "123456");
        await user.click(screen.getByRole("button", { name: "Sign in" }));

        // Back where they were, signed in, with no sign-in screen.
        await waitFor(() =>
          expect(screen.queryByRole("heading", { level: 1, name: "Sign in to Dockwell" })).toBeNull(),
        );
        expect(await screen.findByRole("heading", { level: 1, name: "Servers" })).toBeVisible();
        expect(router.state.location.pathname).toBe("/servers");
        expect(router.state.location.search).toEqual({ server: "srv_2" });
        expect(calls).toEqual([
          "beginStepUp",
          "beginAddPasskey with no proof",
          "signOut",
          "signInWithCode mira@acme.dev",
        ]);
      });

      it("begins a new ceremony after a save the control plane refused, so trying again adds it (#869's review, M1)", async () => {
        const { create: made } = stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", {
          ...release,
          ...codeSignIn(calls, { failsOnce: true }),
          servers: api.servers,
        });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        await user.click(within(offer).getByRole("button", { name: "Add a passkey for this address" }));
        expect(await within(offer).findByText(/That passkey isn't registered for this address/)).toBeVisible();
        // A ceremony works once: a new one is begun at once, for the next click.
        await waitFor(() => expect(calls.filter((c) => c.startsWith("beginAddPasskey"))).toHaveLength(2));

        await user.click(within(offer).getByRole("button", { name: "Add a passkey for this address" }));
        const sheet = await screen.findByRole("dialog", { name: "Add a server" });
        expect(await within(sheet).findByText(/--join TICKET$/)).toBeVisible();
        expect(calls.filter((c) => c.startsWith("finishAddPasskey"))).toEqual([
          "finishAddPasskey cer_1",
          "finishAddPasskey cer_2",
        ]);
        expect(made).toHaveBeenCalledTimes(2);
      });

      it("begins the ceremony again before it ends on the control plane's side, so a late click still adds one (#869's review, M1)", async () => {
        stubPasskeys();
        vi.useFakeTimers({ shouldAdvanceTime: true });
        const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", { ...release, ...codeSignIn(calls), servers: api.servers });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        act(() => vi.advanceTimersByTime(4 * 60_000 + 1_000));
        await waitFor(() => expect(calls.filter((c) => c.startsWith("beginAddPasskey"))).toHaveLength(2));
        await user.click(within(offer).getByRole("button", { name: "Add a passkey for this address" }));
        const sheet = await screen.findByRole("dialog", { name: "Add a server" });
        expect(await within(sheet).findByText(/--join TICKET$/)).toBeVisible();
        expect(calls.filter((c) => c.startsWith("finishAddPasskey"))).toEqual(["finishAddPasskey cer_2"]);
      });

      it("offers to sign in again once the 10 minutes end, as the control plane counts them from this session's start (#869's re-check, N2)", async () => {
        stubPasskeys();
        vi.useFakeTimers({ shouldAdvanceTime: true });
        const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", {
          ...release,
          ...codeSignIn(calls, { startedAgo: 9 * 60_000 + 30_000 }),
          servers: api.servers,
        });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        // A moment before the 10 minutes end, it's still the offer to add one.
        await act(async () => vi.advanceTimersByTime(28_000));
        expect(within(offer).getByRole("button", { name: "Add a passkey for this address" })).toBeVisible();
        // As they end, the offer to sign in again, with no ceremony begun past them.
        await act(async () => vi.advanceTimersByTime(3_000));
        expect(await within(offer).findByRole("button", { name: "Sign in again with your code" })).toBeVisible();
        expect(within(offer).queryByRole("button", { name: "Add a passkey for this address" })).toBeNull();
        expect(offer).toHaveTextContent("Adding one here takes a sign-in from the last 10 minutes.");
        expect(calls.filter((c) => c.startsWith("beginAddPasskey"))).toHaveLength(1);
      });

      it("tries a renewal that failed again shortly, and a re-render starts none of its own (#869's re-check, N3)", async () => {
        // The browser's prompt is closed each time, so each click only re-renders the offer.
        stubPasskeys({ create: "NotAllowedError" });
        vi.useFakeTimers({ shouldAdvanceTime: true });
        const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", {
          ...release,
          ...codeSignIn(calls, { renewalsFail: 1 }),
          servers: api.servers,
        });
        const asks = () => calls.filter((c) => c.startsWith("beginAddPasskey")).length;

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        // At 4 minutes the renewal fails.
        await act(async () => vi.advanceTimersByTime(4 * 60_000 + 1_000));
        await waitFor(() => expect(asks()).toBe(2));
        // Re-renders before the next try start no renewal.
        for (let i = 0; i < 3; i++) {
          await user.click(within(offer).getByRole("button", { name: "Add a passkey for this address" }));
        }
        expect(asks()).toBe(2);
        // A re-render partway through the wait doesn't put the next try off either: 15 s after the failure, it's tried again, and works.
        await act(async () => vi.advanceTimersByTime(10_000));
        await user.click(within(offer).getByRole("button", { name: "Add a passkey for this address" }));
        expect(asks()).toBe(2);
        await act(async () => vi.advanceTimersByTime(6_000));
        await waitFor(() => expect(asks()).toBe(3));
        await act(async () => vi.advanceTimersByTime(60_000));
        expect(asks()).toBe(3);
      });

      for (const [who, method] of [
        ["a sign-in provider", SignInMethod.PROVIDER],
        ["a link from dockwell recover", SignInMethod.LINK],
      ] as const) {
        it(`gives someone with no code, signed in by ${who}, their recover command past the 10 minutes (#869's review, M2)`, async () => {
          stubPasskeys();
          const user = userEvent.setup();
          const calls: string[] = [];
          const api = tickets(JoinReach.ANYWHERE, [{}]);
          renderServers([web1, web2()], "/servers", {
            ...release,
            ...codeSignIn(calls, { fresh: false, codes: false, method }),
            servers: api.servers,
          });

          await user.click(await screen.findByRole("button", { name: "Add server" }));
          const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
          expect(await within(offer).findByText("sudo dockwell recover --user mira@acme.dev")).toBeVisible();
          expect(within(offer).getByRole("button", { name: "Copy command" })).toBeVisible();
          expect(within(offer).queryByRole("button", { name: "Sign in again with your code" })).toBeNull();
          expect(within(offer).queryByRole("button", { name: /Sign in again with/ })).toBeNull();
          await expectAccessible(offer);
          await user.click(within(offer).getByRole("button", { name: "Done" }));
          // Still signed in, as nothing could sign them back in by a code.
          expect(calls).not.toContain("signOut");
          expect(await screen.findByRole("dialog", { name: "Add a server" })).toBeVisible();
        });
      }

      it("gives someone whose authenticator is locked, with no recovery codes left, their recover command (#869's re-check, N1)", async () => {
        stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", {
          ...release,
          ...codeSignIn(calls, { fresh: false, locked: true }),
          servers: api.servers,
        });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        expect(await within(offer).findByText("sudo dockwell recover --user mira@acme.dev")).toBeVisible();
        expect(within(offer).queryByRole("button", { name: "Sign in again with your code" })).toBeNull();
      });

      it("offers the code to someone whose authenticator is locked, while recovery codes are left", async () => {
        stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", {
          ...release,
          ...codeSignIn(calls, { fresh: false, locked: true, recoveryCodesLeft: 3 }),
          servers: api.servers,
        });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        expect(await within(offer).findByRole("button", { name: "Sign in again with your code" })).toBeEnabled();
      });

      it("offers a provider's session the code where code sign-in is on for them", async () => {
        stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", {
          ...release,
          ...codeSignIn(calls, { fresh: false, method: SignInMethod.PROVIDER }),
          servers: api.servers,
        });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        expect(await within(offer).findByRole("button", { name: "Sign in again with your code" })).toBeEnabled();
        expect(offer).not.toHaveTextContent("dockwell recover");
      });

      it("keeps the offer open where signing out fails, says so, and forgets the email it kept (#869's review, L1)", async () => {
        stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", {
          ...release,
          ...codeSignIn(calls, { fresh: false, signOutFails: true }),
          servers: api.servers,
        });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        await user.click(await within(offer).findByRole("button", { name: "Sign in again with your code" }));
        expect(await within(offer).findByText("Couldn't sign out")).toBeVisible();
        expect(offer).toHaveTextContent("You're still signed in here.");
        expect(screen.queryByRole("heading", { level: 1, name: "Sign in to Dockwell" })).toBeNull();
        expect(signingInAgain()).toBeUndefined();
      });

      it("offers to sign in again where the 10 minutes run out while the passkey is made", async () => {
        stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", {
          ...release,
          ...codeSignIn(calls, { lapses: true }),
          servers: api.servers,
        });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        await user.click(within(offer).getByRole("button", { name: "Add a passkey for this address" }));
        expect(await within(offer).findByRole("button", { name: "Sign in again with your code" })).toBeVisible();
        expect(offer).toHaveTextContent("Adding one here takes a sign-in from the last 10 minutes.");
      });

      it("says nothing happened when the offer is turned down", async () => {
        stubPasskeys();
        const user = userEvent.setup();
        const calls: string[] = [];
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        renderServers([web1, web2()], "/servers", { ...release, ...codeSignIn(calls), servers: api.servers });

        await user.click(await screen.findByRole("button", { name: "Add server" }));
        const offer = await screen.findByRole("dialog", { name: "No passkey for this address" });
        await user.click(within(offer).getByRole("button", { name: "Cancel" }));

        const sheet = await screen.findByRole("dialog", { name: "Add a server" });
        expect(await within(sheet).findByText("No command yet")).toBeVisible();
        expect(calls).toEqual(["beginStepUp", "beginAddPasskey with no proof"]);
        expect(api.made.map((r) => r.proof)).toEqual([""]);
      });
    });

    it("says only the control server's network can join through a private address, with the fix beside it", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.SAME_NETWORK, [{}]);
      renderServers([web1, web2()], "/servers", { ...release, ...passkey([]), servers: api.servers });

      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(await within(sheet).findByText("Only servers on web-1's network can join")).toBeVisible();
      expect(sheet).toHaveTextContent("It joins through 203.0.113.7:7443, a private address.");
      await user.click(within(sheet).getByRole("button", { name: "Set public address" }));
      expect(await screen.findByRole("dialog", { name: "Set public address" })).toBeVisible();
    });

    it("gives the join and run commands, with the ticket in place, where the build has no installer", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      renderServers([web1, web2()], "/servers", {
        ...passkey([]),
        servers: api.servers,
        updates: {
          getServerUpdates: () => ({
            dockwell: { controlPlane: "0.2.1-dev", releases: "https://github.com/Dockwell/dockwell/releases" },
          }),
        },
      });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(await within(sheet).findByText("dockwell join TICKET")).toBeVisible();
      expect(within(sheet).getByText("dockwell run", { selector: ".copy-command code" })).toBeVisible();
      expect(sheet).toHaveTextContent("Install the agent of 0.2.1-dev as dockwell first");
      expect(sheet).not.toHaveTextContent("curl");
    });

    it("offers a new command once the ticket runs out", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}], timestampFromDate(new Date(Date.now() - 1000)));
      renderServers([web1, web2()], "/servers", { ...release, ...passkey([]), servers: api.servers });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(await within(sheet).findByText("This command expired")).toBeVisible();
      expect(within(sheet).getByRole("button", { name: "Make a new command" })).toBeEnabled();
    });

    it("adds a server from a phone too, from the header", async () => {
      onPhone();
      const user = userEvent.setup();
      renderServers([web1, web2()], "/servers", {
        ...release,
        ...passkey([]),
        servers: tickets(JoinReach.ANYWHERE, [{}]).servers,
      });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      // Without a passkey to give, the way to it again stays.
      expect(await within(sheet).findByRole("button", { name: "Show the command" })).toBeEnabled();
    });

    it("starts the ticket in the click that opens it, and makes none where no click did", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      // Opened from its address, no click started anything: the way to it is a button.
      const { unmount } = renderServers([web1, web2()], "/servers?add=1", {
        ...release,
        ...passkey([]),
        servers: api.servers,
      });
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(within(sheet).getByRole("button", { name: "Show the command" })).toBeEnabled();
      expect(api.made).toHaveLength(0);
      await user.click(within(sheet).getByRole("button", { name: "Show the command" }));
      expect(await within(sheet).findByText("Waiting for the server to join")).toBeVisible();
      unmount();

      // From Add server, the click starts it, once: the sheet takes it rather than asking again.
      const clicked = tickets(JoinReach.ANYWHERE, [{}]);
      renderServers([web1, web2()], "/servers", { ...release, ...passkey([]), servers: clicked.servers });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const opened = await screen.findByRole("dialog", { name: "Add a server" });
      expect(await within(opened).findByText("Waiting for the server to join")).toBeVisible();
      // Without a proof, then with the passkey's: one ticket.
      expect(clicked.made.map((r) => r.proof)).toEqual(["", "proof-1"]);
    });

    it("adds a server from the command bar, from any page, with the ticket its click started", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      renderServers([web1, web2()], "/servers/srv_1", { ...release, ...passkey([]), servers: api.servers });
      await screen.findByRole("heading", { level: 1, name: "web-1" });
      await user.click(screen.getByRole("button", { name: "Search or run a command" }));
      const bar = screen.getByRole("dialog", { name: "Command bar" });
      await user.click(await within(bar).findByRole("option", { name: /Add a server/ }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(await within(sheet).findByText("Waiting for the server to join")).toBeVisible();
      expect(api.made.map((r) => r.proof)).toEqual(["", "proof-1"]);
    });

    it("opens from the command bar on Servers itself, and leaves no ticket for a later visit (#800's review, M1)", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      const first = renderServers([web1, web2()], "/servers", { ...release, ...passkey([]), servers: api.servers });
      await screen.findByRole("heading", { level: 1, name: "Servers" });
      await user.click(screen.getByRole("button", { name: "Search or run a command" }));
      await user.click(
        await within(screen.getByRole("dialog", { name: "Command bar" })).findByRole("option", {
          name: /Add a server/,
        }),
      );
      // The same page, only its address changed: the sheet opens with the ticket that click started.
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(await within(sheet).findByText("Waiting for the server to join")).toBeVisible();
      expect(api.made.map((r) => r.proof)).toEqual(["", "proof-1"]);
      await user.click(within(sheet).getByRole("button", { name: "Done" }));
      first.unmount();

      // A later visit by address finds no ticket, and makes none without a click.
      const later = tickets(JoinReach.ANYWHERE, [{}]);
      renderServers([web1, web2()], "/servers?add=1", { ...release, ...passkey([]), servers: later.servers });
      const again = await screen.findByRole("dialog", { name: "Add a server" });
      expect(within(again).getByRole("button", { name: "Show the command" })).toBeEnabled();
      expect(again).not.toHaveTextContent("TICKET");
      expect(later.made).toHaveLength(0);
    });

    it("lets a handed ticket go when nobody takes it in time (#800's review, M1)", async () => {
      stubPasskeys();
      vi.useFakeTimers({ shouldAdvanceTime: true });
      const transport = createRouterTransport(() => {});
      const { handOverJoinTicket } = await import("./AddServerSheet");
      handOverJoinTicket(transport);
      await vi.advanceTimersByTimeAsync(11_000);
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      renderServers([web1, web2()], "/servers?add=1", { ...release, ...passkey([]), servers: api.servers });
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(within(sheet).getByRole("button", { name: "Show the command" })).toBeEnabled();
      // The stale ticket, whose transport answers nothing, would have failed here had it been taken.
      await vi.advanceTimersByTimeAsync(200);
      expect(within(sheet).queryByText("No command yet")).toBeNull();
      vi.useRealTimers();
    });

    it("stops the ticket new labels replace, keeps it for unchanged ones, and stops nothing on show as it closes", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      renderServers([web1, web2()], "/servers", { ...release, ...passkey([]), servers: api.servers });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      await within(sheet).findByText("Waiting for the server to join");
      expect(sheet).toHaveTextContent("Works once · expires in 59 min");

      // Unchanged labels make nothing new.
      await user.click(within(sheet).getByRole("button", { name: "Add labels" }));
      expect(within(sheet).queryByText("The command above stops working once the new one is made")).toBeNull();
      await user.click(within(sheet).getByRole("button", { name: "Make it with these labels" }));
      expect(api.made.filter((r) => r.proof)).toHaveLength(1);

      // New ones make another, and the one they replace stops.
      await user.click(within(sheet).getByRole("button", { name: "Add labels" }));
      await user.type(within(sheet).getByRole("combobox", { name: /^Labels/ }), "region:eu{Enter}");
      expect(within(sheet).getByText("The command above stops working once the new one is made")).toBeVisible();
      await user.click(within(sheet).getByRole("button", { name: "Make it with these labels" }));
      await within(sheet).findByText("Joins with");
      await waitFor(() => expect(api.revoked).toEqual(["jtk_1"]));

      // Closing stops nothing: the command on show may be pasted on the new server after.
      await user.click(within(sheet).getByRole("button", { name: "Done" }));
      await new Promise((r) => setTimeout(r, 50));
      expect(api.revoked).toEqual(["jtk_1"]);
    });

    it("has the waiting commands read again once it makes one (#800)", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      const listJoinTickets = vi.fn(() => ({ tickets: [] }));
      renderServers([web1, web2()], "/servers", {
        ...release,
        ...passkey([]),
        servers: { ...api.servers, listJoinTickets },
      });
      await waitFor(() => expect(listJoinTickets).toHaveBeenCalled());
      const before = listJoinTickets.mock.calls.length;
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      await within(await screen.findByRole("dialog", { name: "Add a server" })).findByText(
        "Waiting for the server to join",
      );
      await waitFor(() => expect(listJoinTickets.mock.calls.length).toBeGreaterThan(before));
    });

    it("stops a ticket that arrives after the sheet closed, as nothing will show it", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      let answer: () => void = () => {};
      const revoked: string[] = [];
      renderServers([web1, web2()], "/servers", {
        ...release,
        ...passkey([]),
        servers: {
          createJoinTicket: (req: CreateJoinTicketRequest) => {
            if (!req.proof) throw authError(Code.PermissionDenied, "needs_step_up", "this needs your passkey just now");
            return new Promise((resolve) => {
              answer = () =>
                resolve({
                  ticket: {
                    id: "jtk_late",
                    state: JoinTicketState.WAITING,
                    expireTime: timestampFromDate(new Date(Date.now() + 3_600_000)),
                  },
                  value: "TICKET",
                });
            });
          },
          getJoinTicket: () => ({ ticket: { id: "jtk_late", state: JoinTicketState.WAITING } }),
          revokeJoinTicket: (req: { id: string }) => {
            revoked.push(req.id);
            return {};
          },
        },
      });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      await user.click(within(sheet).getByRole("button", { name: "Done" }));
      await waitFor(() => expect(screen.queryByRole("dialog", { name: "Add a server" })).toBeNull());
      answer();
      await waitFor(() => expect(revoked).toEqual(["jtk_late"]));
    });

    it("stops a command bar's ticket nothing took once its time is up (#800's review, L4)", async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      const revoked: string[] = [];
      const transport = createRouterTransport(({ service }) =>
        service(ServerService, {
          createJoinTicket: () => ({ ticket: { id: "jtk_lost", state: JoinTicketState.WAITING }, value: "TICKET" }),
          revokeJoinTicket: (req) => {
            revoked.push(req.id);
            return {};
          },
        }),
      );
      const { handOverJoinTicket } = await import("./AddServerSheet");
      handOverJoinTicket(transport);
      await vi.advanceTimersByTimeAsync(5_000);
      expect(revoked).toEqual([]);
      await vi.advanceTimersByTimeAsync(6_000);
      await waitFor(() => expect(revoked).toEqual(["jtk_lost"]));
    });

    it("stops nothing a server joined with as the sheet closes", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [
        {},
        { state: JoinTicketState.JOINED, serverId: "srv_3", serverName: "web-3" },
      ]);
      renderServers([web1, web2()], "/servers", { ...release, ...passkey([]), servers: api.servers });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      await within(sheet).findByText("web-3 joined, starting its agent", {}, { timeout: 5000 });
      await user.click(within(sheet).getByRole("button", { name: "Done" }));
      await new Promise((r) => setTimeout(r, 50));
      expect(api.revoked).toEqual([]);
    });

    it("brings an open sheet to the front from the command bar, and makes nothing (#858's N4)", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      renderServers([web1, web2()], "/servers?add=1", { ...release, ...passkey([]), servers: api.servers });
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      await user.click(within(sheet).getByRole("button", { name: "Show the command" }));
      await within(sheet).findByText("Waiting for the server to join");
      const before = api.made.length;
      await user.keyboard("{Control>}k{/Control}");
      await user.click(
        await within(screen.getByRole("dialog", { name: "Command bar" })).findByRole("option", {
          name: /Add a server/,
        }),
      );
      await waitFor(() => expect(within(sheet).getByRole("button", { name: "Done" })).toHaveFocus());
      expect(api.made).toHaveLength(before);
      expect(api.revoked).toEqual([]);
    });

    it("keeps the command bar's ticket through a page that mounts twice, and stops one nothing took (#858's N2)", async () => {
      stubPasskeys();
      configure({ reactStrictMode: true });
      try {
        const user = userEvent.setup();
        const api = tickets(JoinReach.ANYWHERE, [{}]);
        const first = renderServers([web1, web2()], "/servers/srv_1", {
          ...release,
          ...passkey([]),
          servers: api.servers,
        });
        await screen.findByRole("heading", { level: 1, name: "web-1" });
        await user.click(screen.getByRole("button", { name: "Search or run a command" }));
        await user.click(
          await within(screen.getByRole("dialog", { name: "Command bar" })).findByRole("option", {
            name: /Add a server/,
          }),
        );
        const sheet = await screen.findByRole("dialog", { name: "Add a server" });
        expect(await within(sheet).findByText("Waiting for the server to join")).toBeVisible();
        expect(api.made.filter((r) => r.proof)).toHaveLength(1);
        first.unmount();
      } finally {
        configure({ reactStrictMode: false });
      }

      // Handed over, then let go of before anything took it: it's stopped once made.
      const revoked: string[] = [];
      const transport = createRouterTransport(({ service }) =>
        service(ServerService, {
          // Within the hour a passkey covers, it's made with no proof.
          createJoinTicket: () => ({ ticket: { id: "jtk_9", state: JoinTicketState.WAITING }, value: "TICKET" }),
          revokeJoinTicket: (req) => {
            revoked.push(req.id);
            return {};
          },
        }),
      );
      const { handOverJoinTicket, dropHandedJoinTicket } = await import("./AddServerSheet");
      handOverJoinTicket(transport);
      dropHandedJoinTicket();
      await waitFor(() => expect(revoked).toEqual(["jtk_9"]));
    });

    it("says nothing was made when the passkey doesn't confirm it", async () => {
      stubPasskeys({ get: "NotAllowedError" });
      const user = userEvent.setup();
      const api = tickets(JoinReach.ANYWHERE, [{}]);
      renderServers([web1, web2()], "/servers", { ...release, ...passkey([]), servers: api.servers });
      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      expect(
        await within(sheet).findByText("Your passkey didn't confirm it, so there's no command yet. Try again."),
      ).toBeVisible();
      expect(within(sheet).getByRole("button", { name: "Show the command" })).toBeEnabled();
    });
  });

  it("lists what needs attention on a phone, and holds the server chosen with the way to its page", async () => {
    onPhone();
    const user = userEvent.setup();
    renderServers([web1, web2({ connection: Connection.UNREACHABLE })]);

    const attention = await screen.findByRole("region", { name: "Needs attention" });
    const row = within(attention).getByRole("button", { name: /web-2/ });
    expect(row).toHaveAttribute("aria-pressed", "true");
    expect(row).toHaveTextContent("Down");
    expect(within(attention).queryByRole("button", { name: /web-1/ })).toBeNull();
    // Every other server is there by name too, a tap away (#795).
    const others = screen.getByRole("region", { name: "Every other server" });
    expect(within(others).getByRole("button", { name: /web-1/ })).toHaveTextContent("Healthy");
    const chosen = screen.getByRole("region", { name: "Chosen server" });
    expect(within(chosen).getByRole("link", { name: "Open" })).toHaveAttribute("href", "/servers/srv_2");

    // The map is a picture on a phone, too small for a finger: a server is chosen by its row.
    expect(within(screen.getByRole("region", { name: "Servers at a glance" })).queryAllByRole("button")).toHaveLength(
      0,
    );
    await user.click(within(others).getByRole("button", { name: /web-1/ }));
    expect(
      within(screen.getByRole("region", { name: "Chosen server" })).getByRole("link", { name: "Open" }),
    ).toHaveAttribute("href", "/servers/srv_1");
  });

  it("lets go of the server chosen on a phone: its close, a tap elsewhere, or a drag along the list (#1049, G2)", async () => {
    onPhone();
    const user = userEvent.setup();
    renderServers([web1, web2({ connection: Connection.UNREACHABLE })]);
    const chosen = await screen.findByRole("region", { name: "Chosen server" });
    await user.click(within(chosen).getByRole("button", { name: "Close web-2" }));
    expect(screen.queryByRole("region", { name: "Chosen server" })).toBeNull();
    // Focus goes back to the row it was opened from, not to the page (L6).
    await waitFor(() => expect(document.activeElement).toHaveAttribute("data-server", "srv_2"));

    const others = screen.getByRole("region", { name: "Every other server" });
    await user.click(within(others).getByRole("button", { name: /web-1/ }));
    await screen.findByRole("region", { name: "Chosen server" });
    await user.click(screen.getByRole("heading", { name: "Every other server" }));
    expect(screen.queryByRole("region", { name: "Chosen server" })).toBeNull();

    await user.click(within(others).getByRole("button", { name: /web-1/ }));
    await screen.findByRole("region", { name: "Chosen server" });
    // A drag along the list lets go of it; a nudge doesn't.
    const list = screen.getByRole("region", { name: "Every other server" });
    fireEvent.touchStart(list, { touches: [{ clientY: 300 }] });
    fireEvent.touchMove(list, { touches: [{ clientY: 290 }] });
    expect(screen.getByRole("region", { name: "Chosen server" })).toBeVisible();
    fireEvent.touchMove(list, { touches: [{ clientY: 200 }] });
    await waitFor(() => expect(screen.queryByRole("region", { name: "Chosen server" })).toBeNull());
  });

  it("lists every server by name on a phone when none needs attention (#795)", async () => {
    onPhone();
    renderServers([web1, web2()]);
    const every = await screen.findByRole("region", { name: "Every server" });
    expect(within(every).getAllByRole("button")).toHaveLength(2);
    expect(within(every).getByRole("button", { name: /web-1/ })).toBeVisible();
    expect(within(every).getByRole("button", { name: /web-2/ })).toBeVisible();
    expect(screen.queryByRole("region", { name: "Needs attention" })).toBeNull();
  });

  it("picks servers for a fleet action, and runs one on them", async () => {
    const user = userEvent.setup();
    renderServers([web1, web2()], "/servers?closed=true");

    const table = await screen.findByRole("table", { name: "Servers, sorted by name" });
    expect(screen.queryByRole("region", { name: "Picked servers" })).toBeNull();
    await user.click(within(table).getByRole("checkbox", { name: "web-2" }));
    const bar = screen.getByRole("region", { name: "Picked servers" });
    expect(bar).toHaveTextContent("1 selectedweb-2");
    const all = within(table).getByRole("checkbox", { name: "Pick every server shown" });
    expect(all).toHaveProperty("indeterminate", true);
    await user.click(all);
    expect(bar).toHaveTextContent("2 selectedweb-1, web-2");
    expect(within(bar).getByRole("link", { name: "Run fleet action" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_1%2Csrv_2",
    );
    // Picking doesn't open a server, and Clear takes the picks away.
    expect(screen.queryByRole("complementary", { name: "web-2" })).toBeNull();
    await user.click(within(bar).getByRole("button", { name: "Clear" }));
    expect(screen.queryByRole("region", { name: "Picked servers" })).toBeNull();
  });

  describe("labels", () => {
    const eu = aServer({ ...web1, labels: { region: "eu", pool: "web" } });
    const us = web2({ labels: { region: "us", pool: "web" } });
    const db = aServer({ id: "srv_3", name: "db-1", labels: { pool: "db" } });

    it("lists the servers a selector matches, groups their tiles by region, and keeps both in the URL", async () => {
      const user = userEvent.setup();
      const { router } = renderServers([eu, us, db], "/servers?closed=true");

      expect(
        await screen.findByText("3 servers in 2 regions, 1 without a region", { selector: ".page-lead" }),
      ).toBeVisible();
      // Grouped by region first, with what has none last.
      const map = screen.getByRole("region", { name: "Servers at a glance" });
      expect(within(map).getByText("eu")).toBeVisible();
      expect(within(map).getByText("us")).toBeVisible();
      expect(within(map).getByText("No region")).toBeVisible();

      const field = screen.getByRole("combobox", { name: "Add a label to the selector" });
      await user.type(field, "pool:web{Enter}");
      await waitFor(() => expect(router.state.location.search).toEqual({ closed: true, selector: "pool:web" }));
      expect(await screen.findByText("2 match")).toBeVisible();
      const table = screen.getByRole("table", { name: "Servers matching pool:web, sorted by name" });
      expect(within(table).getAllByRole("row")).toHaveLength(3);
      expect(within(table).queryByText("db-1")).toBeNull();

      // A term it can't read says why, in the server's words, and isn't added.
      await user.type(field, "Reg!on{Enter}");
      expect(await screen.findByRole("alert")).toHaveTextContent(
        "It has !, and a label holds letters, digits, -, _ and . alone",
      );
      await user.clear(field);
      await user.type(field, "!region:eu{Enter}");
      await waitFor(() => expect(screen.getByText("1 matches")).toBeVisible());
      expect(router.state.location.search).toMatchObject({ selector: "pool:web !region:eu" });

      await user.type(field, "pool:db{Enter}");
      expect(await screen.findByText("No server matches")).toBeVisible();
      await user.click(screen.getByRole("button", { name: "Clear the filter" }));
      await waitFor(() => expect(router.state.location.search).toEqual({ closed: true }));

      // Group by another key, or none.
      await user.selectOptions(screen.getByRole("combobox", { name: "Group the servers" }), "Group by pool");
      await waitFor(() => expect(router.state.location.search).toMatchObject({ group: "pool" }));
      const byPool = screen.getByRole("region", { name: "Servers at a glance" });
      await waitFor(() => expect(within(byPool).getByText("db")).toBeVisible());
      expect(within(byPool).queryByText("eu")).toBeNull();
      await user.selectOptions(screen.getByRole("combobox", { name: "Group the servers" }), "No groups");
      await waitFor(() => expect(router.state.location.search).toMatchObject({ group: "-" }));
      const flat = screen.getByRole("region", { name: "Servers at a glance" });
      await waitFor(() => expect(within(flat).queryByText("web")).toBeNull());
    });

    it("matches nothing while the selector has a term it can't read, and shows it until it's removed", async () => {
      const user = userEvent.setup();
      // As from an address someone typed or shared.
      const { router } = renderServers([eu, us, db], "/servers?closed=true&selector=pool%3Aweb+bad%21term");

      expect(await screen.findByText("No server matches")).toBeVisible();
      expect(screen.getByText("0 match")).toBeVisible();
      expect(screen.getByRole("alert")).toHaveTextContent(
        "bad!term can't be read, so no server matches. It has !, and a label holds letters, digits, -, _ and . alone",
      );
      await user.click(screen.getByRole("button", { name: "Remove bad!term" }));
      await waitFor(() => expect(router.state.location.search).toEqual({ closed: true, selector: "pool:web" }));
      expect(await screen.findByText("2 match")).toBeVisible();
      expect(screen.queryByRole("alert")).toBeNull();
    });

    it("groups by a key named none, apart from no groups", async () => {
      const user = userEvent.setup();
      const odd = aServer({ ...web1, labels: { none: "x" } });
      const { router } = renderServers([odd, web2()], "/servers?closed=true&group=none");
      const map = await screen.findByRole("region", { name: "Servers at a glance" });
      expect(within(map).getByText("x")).toBeVisible();
      await user.selectOptions(screen.getByRole("combobox", { name: "Group the servers" }), "No groups");
      await waitFor(() => expect(router.state.location.search).toMatchObject({ group: "-" }));
    });

    it("shows no selector for a fleet without labels", async () => {
      renderServers([web1, web2()]);
      await screen.findByRole("table", { name: "Servers, sorted by name" });
      expect(screen.queryByRole("combobox", { name: "Add a label to the selector" })).toBeNull();
    });

    it("edits a server's labels from the inspector, offering what the fleet uses, and plans them", async () => {
      const user = userEvent.setup();
      const planned: PlanServerLabelsRequest[] = [];
      const host = { kind: "server.host", scope: "srv_1", name: "host" };
      const change = create(ChangeSchema, {
        id: "chg_labels",
        summary: "Label web-1 tier:db, without pool",
        state: ChangeState.PLANNED,
        proposedVia: Surface.PANEL,
        plan: {
          fingerprint: "1a2b3c4d5e6f708192a3b4c5d6e7f809",
          resources: [
            {
              id: "res_host",
              resource: host,
              action: PlanAction.UPDATE,
              servers: ["srv_1"],
              changes: [
                { path: "labels[pool]", op: FieldOp.REMOVED, from: "web" },
                { path: "labels[tier]", op: FieldOp.ADDED, to: "db" },
              ],
            },
          ],
          // As the engine plans it: a server with no step isn't among the plan's servers.
          servers: [],
          notes: [{ reason: "labels_only", names: ["web-1"], named: true, message: "Changes labels alone" }],
        },
      });
      renderServers([eu, us, db], "/servers?server=srv_1", {
        changes: {
          planServerLabels: (req: PlanServerLabelsRequest) => {
            planned.push(req);
            return { change };
          },
          getChange: () => ({ change }),
          watchChange: feed<WatchChangeResponse>().stream,
        },
      });

      const inspector = await screen.findByRole("complementary", { name: "web-1" });
      expect(inspector).toHaveTextContent("Labelspool:webregion:eu");
      await user.click(within(inspector).getByRole("button", { name: "Edit web-1's labels" }));
      const sheet = await screen.findByRole("dialog", { name: "Server labels" });
      const field = within(sheet).getByRole("combobox", { name: "Labels" });
      // What the fleet uses, but what it has, is offered.
      const offered = [...(sheet.querySelectorAll("datalist option") as NodeListOf<HTMLOptionElement>)].map(
        (o) => o.value,
      );
      expect(offered).toEqual(["pool:db", "region:us", "pool:", "region:"]);
      // And in view, a click each (#800).
      const quick = within(sheet).getByRole("list", { name: "Labels to add" });
      expect(
        within(quick)
          .getAllByRole("button")
          .map((b) => b.textContent),
      ).toEqual(["pool:db", "region:us"]);
      expect(sheet).toHaveTextContent("Nothing restarts");
      expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();

      await user.click(within(sheet).getByRole("button", { name: "Remove pool:web" }));
      await user.type(field, "tier:db{Enter}");
      await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
      await waitFor(() => expect(planned).toHaveLength(1));
      expect(planned[0]).toMatchObject({ serverIds: ["srv_1"], set: ["tier:db"], remove: ["pool"] });
      expect(await screen.findByText("Labels alone: no step runs on web-1, online or offline.")).toBeVisible();
      // The host goes by its server's name, and its labels as the panel writes them.
      const plan = screen.getByRole("dialog", { name: "Review plan" });
      expect(plan).toHaveTextContent("web-1");
      expect(plan).toHaveTextContent("tier:db");
      expect(plan).toHaveTextContent("pool:web");
      expect(plan).not.toHaveTextContent("tier=db");
      expect(plan).not.toHaveTextContent("server.host");
      expect(plan).toHaveTextContent("web-1 · no step, nothing goes down");
    });

    it("offers the keys a fleet is grouped by where it has no labels yet", async () => {
      const user = userEvent.setup();
      renderServers([web1, web2()], "/servers/srv_1");
      await user.click(await screen.findByRole("button", { name: "Add labels" }));
      const sheet = await screen.findByRole("dialog", { name: "Server labels" });
      const quick = within(sheet).getByRole("list", { name: "Labels to add" });
      expect(
        within(quick)
          .getAllByRole("button")
          .map((b) => b.textContent),
      ).toEqual(["region:", "pool:", "role:", "env:"]);
      // A key leaves its value to type.
      await user.click(within(quick).getByRole("button", { name: "region:" }));
      const field = within(sheet).getByRole("combobox", { name: "Labels" });
      expect(field).toHaveValue("region:");
      expect(field).toHaveFocus();
      await user.type(field, "eu{Enter}");
      expect(within(quick).queryByRole("button", { name: "region:" })).toBeNull();
      expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled();
    });

    it("gives a new server labels as it joins", async () => {
      stubPasskeys();
      const user = userEvent.setup();
      const made: CreateJoinTicketRequest[] = [];
      renderServers([eu, us], "/servers?closed=true", {
        auth: {
          beginStepUp: () => ({
            ceremonyId: "cer_1",
            optionsJson: JSON.stringify({ challenge: "AAAA", allowCredentials: [] }),
          }),
          finishStepUp: () => ({ proof: "proof-1" }),
        },
        servers: {
          createJoinTicket: (req: CreateJoinTicketRequest) => {
            made.push(req);
            if (!req.proof) throw authError(Code.PermissionDenied, "needs_step_up", "this needs your passkey just now");
            const labels = Object.fromEntries(req.labels.map((l) => l.split(":") as [string, string]));
            return {
              ticket: {
                id: "jtk_1",
                state: JoinTicketState.WAITING,
                labels,
                addresses: [{ url: "https://203.0.113.7:7443", reach: JoinReach.ANYWHERE }],
              },
              value: "TICKET",
            };
          },
          getJoinTicket: () => ({ ticket: { id: "jtk_1", state: JoinTicketState.WAITING } }),
        },
      });

      await user.click(await screen.findByRole("button", { name: "Add server" }));
      const sheet = await screen.findByRole("dialog", { name: "Add a server" });
      // The command comes first, as the sheet opens (#800); labels are a step away, and make it again.
      await within(sheet).findByText("Waiting for the server to join");
      expect(made.at(-1)?.labels).toEqual([]);
      await user.click(within(sheet).getByRole("button", { name: "Add labels" }));
      const field = within(sheet).getByRole("combobox", { name: /^Labels/ });
      await user.type(field, "region:eu{Enter}pool:web{Enter}");
      await user.click(within(sheet).getByRole("button", { name: "Make it with these labels" }));
      await within(sheet).findByText("Joins with");
      expect(made.at(-1)?.labels).toEqual(["pool:web", "region:eu"]);
      expect(sheet).toHaveTextContent("Joins withpool:webregion:eu");
    });
  });

  it("passes axe, wide and on a phone", async () => {
    const wide = renderServers([web1, web2({ connection: Connection.UNREACHABLE })]);
    await screen.findByRole("complementary", { name: "web-2" });
    await expectAccessible(wide.container);
    wide.unmount();

    onPhone();
    const phone = renderServers([web1, web2({ connection: Connection.UNREACHABLE })]);
    await screen.findByRole("region", { name: "Chosen server" });
    await expectAccessible(phone.container);
  });
});

describe("join commands waiting (#800)", () => {
  const inMinutes = (m: number) => timestampFromDate(new Date(Date.now() + m * 60_000 + 30_000));
  const waiting = (id: string, minutes: number) => ({
    id,
    state: JoinTicketState.WAITING,
    expireTime: inMinutes(minutes),
  });

  it("says one is waiting, with Stop, which revokes it and the line goes", async () => {
    const user = userEvent.setup();
    let open = [waiting("jtk_1", 52)];
    const revoked: string[] = [];
    renderServers([web1, web2()], "/servers", {
      servers: {
        listJoinTickets: () => ({ tickets: open }),
        revokeJoinTicket: (req: { id: string }) => {
          revoked.push(req.id);
          open = open.filter((w) => w.id !== req.id);
          return {};
        },
      },
    });
    const band = await screen.findByRole("region", { name: "Join commands waiting" });
    expect(band).toHaveTextContent("1 join command waiting · expires in 52 min");
    await user.click(within(band).getByRole("button", { name: "Stop" }));
    await waitFor(() => expect(screen.queryByRole("region", { name: "Join commands waiting" })).toBeNull());
    expect(revoked).toEqual(["jtk_1"]);
  });

  it("says how many wait and when the first expires, and Stop all revokes each", async () => {
    const user = userEvent.setup();
    let open = [waiting("jtk_3", 40), waiting("jtk_2", 12), waiting("jtk_1", 55)];
    const revoked: string[] = [];
    renderServers([web1, web2()], "/servers", {
      servers: {
        listJoinTickets: () => ({ tickets: open }),
        revokeJoinTicket: (req: { id: string }) => {
          revoked.push(req.id);
          open = open.filter((w) => w.id !== req.id);
          return {};
        },
      },
    });
    const band = await screen.findByRole("region", { name: "Join commands waiting" });
    expect(band).toHaveTextContent("3 join commands waiting · the first expires in 12 min");
    await user.click(within(band).getByRole("button", { name: "Stop all" }));
    await waitFor(() => expect(screen.queryByRole("region", { name: "Join commands waiting" })).toBeNull());
    expect([...revoked].sort()).toEqual(["jtk_1", "jtk_2", "jtk_3"]);
  });

  it("says what a failed Stop means and what to do, and keeps the line", async () => {
    const user = userEvent.setup();
    renderServers([web1, web2()], "/servers", {
      servers: {
        listJoinTickets: () => ({ tickets: [waiting("jtk_1", 30)] }),
        revokeJoinTicket: () => {
          throw new ConnectError("the control plane's store is read-only just now", Code.Unavailable);
        },
      },
    });
    const band = await screen.findByRole("region", { name: "Join commands waiting" });
    await user.click(within(band).getByRole("button", { name: "Stop" }));
    expect(await within(band).findByRole("alert")).toHaveTextContent(
      /^Couldn't stop 1 join command: .*read-only just now.* It works until it expires\. Try Stop again\.$/,
    );
    expect(band).toHaveTextContent("1 join command waiting");
  });

  it("counts a ticket that joined or went meanwhile as stopped, and explains only the rest (#800's review, M1)", async () => {
    const user = userEvent.setup();
    let open = [waiting("jtk_1", 40), waiting("jtk_2", 12), waiting("jtk_3", 55)];
    renderServers([web1, web2()], "/servers", {
      servers: {
        listJoinTickets: () => ({ tickets: open }),
        revokeJoinTicket: (req: { id: string }) => {
          if (req.id === "jtk_1") {
            open = open.filter((w) => w.id !== "jtk_1");
            throw new ConnectError(
              "a server joined with join ticket jtk_1 already, so there's nothing to revoke. Remove the server from the fleet instead",
              Code.FailedPrecondition,
            );
          }
          if (req.id === "jtk_2") throw new ConnectError("the store is read-only just now", Code.Unavailable);
          open = open.filter((w) => w.id !== req.id);
          return {};
        },
      },
    });
    const band = await screen.findByRole("region", { name: "Join commands waiting" });
    await user.click(within(band).getByRole("button", { name: "Stop all" }));
    const alert = await within(band).findByRole("alert");
    expect(alert).toHaveTextContent(
      /^Couldn't stop 1 join command: .*read-only just now.* It works until it expires\. Try Stop again\.$/,
    );
    expect(alert).not.toHaveTextContent("Remove the server");
    expect(band).toHaveTextContent("1 join command waiting · expires in 12 min");
  });

  it("opens into a row each, with its expiry, its labels and its own Stop (#800's review, M2)", async () => {
    const user = userEvent.setup();
    let open = [{ ...waiting("jtk_2", 40), labels: { region: "eu", pool: "web" } }, waiting("jtk_1", 12)];
    const revoked: string[] = [];
    renderServers([web1, web2()], "/servers", {
      servers: {
        listJoinTickets: () => ({ tickets: open }),
        revokeJoinTicket: (req: { id: string }) => {
          revoked.push(req.id);
          open = open.filter((w) => w.id !== req.id);
          return {};
        },
      },
    });
    const band = await screen.findByRole("region", { name: "Join commands waiting" });
    const toggle = within(band).getByRole("button", { name: /2 join commands waiting/ });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    await user.click(toggle);
    const rows = within(within(band).getByRole("list", { name: "Join commands waiting, one by one" })).getAllByRole(
      "listitem",
    );
    expect(rows.map((r) => r.textContent)).toEqual(["Expires in 40 minpool:webregion:euStop", "Expires in 12 minStop"]);
    await user.click(
      within(rows[0] as HTMLElement).getByRole("button", {
        name: "Stop the join command for pool:web region:eu that expires in 40 min",
      }),
    );
    await waitFor(() => expect(band).toHaveTextContent("1 join command waiting · expires in 12 min"));
    expect(revoked).toEqual(["jtk_2"]);
    expect(within(band).getByRole("button", { name: "Stop" })).toBeVisible();
  });

  it("names each row's Stop apart, and opens its rows only when asked (#800's re-check, N1, N3)", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    let open = [waiting("jtk_2", 30), waiting("jtk_1", 30)];
    let read = 0;
    const listJoinTickets = vi.fn(() => {
      read++;
      return { tickets: open };
    });
    renderServers([web1, web2()], "/servers", { servers: { listJoinTickets } });
    const band = await screen.findByRole("region", { name: "Join commands waiting" });
    await user.click(within(band).getByRole("button", { name: /2 join commands waiting/ }));
    // Two made in the same minute, with no labels: told apart by their place.
    expect(
      within(band).getByRole("button", { name: "Stop join command 1 of 2, which expires in 30 min" }),
    ).toBeVisible();
    expect(
      within(band).getByRole("button", { name: "Stop join command 2 of 2, which expires in 30 min" }),
    ).toBeVisible();

    // Down to one, then two again: the rows stay closed until asked.
    open = [waiting("jtk_2", 30)];
    const reads = read;
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    await waitFor(() => expect(read).toBeGreaterThan(reads));
    await waitFor(() => expect(band).toHaveTextContent("1 join command waiting"));
    open = [waiting("jtk_3", 50), waiting("jtk_2", 30)];
    const again = read;
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    await waitFor(() => expect(read).toBeGreaterThan(again));
    const toggle = await within(band).findByRole("button", { name: /2 join commands waiting/ });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(within(band).queryByRole("list")).toBeNull();
  });

  it("shows what the server lists, though the browser's clock has run past it (#800's review, L3)", async () => {
    renderServers([web1, web2()], "/servers", {
      // The server, by its own clock, still lists it; the browser's says it expired a while ago.
      servers: { listJoinTickets: () => ({ tickets: [{ ...waiting("jtk_1", -30) }] }) },
    });
    const band = await screen.findByRole("region", { name: "Join commands waiting" });
    expect(band).toHaveTextContent("1 join command waiting · expires in 1 min");
  });

  it("isn't there with none waiting, nor for someone who may not read them", async () => {
    const listJoinTickets = vi.fn(() => ({ tickets: [] }));
    const { unmount } = renderServers([web1, web2()], "/servers", { servers: { listJoinTickets } });
    await waitFor(() => expect(listJoinTickets).toHaveBeenCalled());
    expect(screen.queryByRole("region", { name: "Join commands waiting" })).toBeNull();
    unmount();

    const asked = vi.fn(() => ({ tickets: [waiting("jtk_1", 30)] }));
    renderServers([web1, web2()], "/servers", {
      servers: { listJoinTickets: asked },
      auth: {
        getAuthState: () =>
          authState({
            user: { ...mira, role: Role.UNSPECIFIED },
            grants: [{ projectId: "prj_1", role: Role.DEVELOPER }],
          }),
      },
    });
    await screen.findByRole("heading", { level: 1, name: "Servers" });
    await new Promise((r) => setTimeout(r, 50));
    expect(asked).not.toHaveBeenCalled();
    expect(screen.queryByRole("region", { name: "Join commands waiting" })).toBeNull();
  });
});

describe("Servers, a long address and a rename", () => {
  const LONG = "2001:db8:7e92:6700:2a0:98ff:fe27:77cc";

  it("keeps a long address to its column, its start and end in sight, whole on hover and to copy", async () => {
    // After userEvent's own clipboard, so the button writes to this one.
    const user = userEvent.setup();
    const writeText = vi.fn(() => Promise.resolve());
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    renderServers([
      web1,
      web2({ inventory: create(ServerInventorySchema, { osName: "Debian GNU/Linux 13", addresses: [LONG] }) }),
    ]);
    const row = await rowOf(/^web-2/);
    const address = row.querySelector(".servers-table-address") as HTMLElement;
    expect(address).toHaveAttribute("title", LONG);
    // The text is the whole address, for copying by hand and for a screen reader; its last two groups always show.
    expect(address.querySelector("code")).toHaveTextContent(LONG);
    expect(address.querySelector(".middle-name-tail")).toHaveTextContent("fe27:77cc");
    await user.click(within(row).getByRole("button", { name: `Copy ${LONG}` }));
    expect(writeText).toHaveBeenCalledWith(LONG);
    // Copying isn't choosing the row.
    expect(screen.queryByRole("complementary")).toBeNull();
    // An IPv4 address is short enough to show whole.
    expect((await rowOf(/^web-1/)).querySelector(".middle-name-tail")).toBeNull();
  });

  it("renames a server from its row menu, saying as it's typed what's wrong and offering a free name", async () => {
    const renameServer = vi.fn((req: { id: string; name: string }) => ({ server: web2({ name: req.name }) }));
    renderServers([web1, web2()], "/servers?closed=true", { servers: { renameServer } });
    const user = userEvent.setup();
    const row = await rowOf(/^web-2/);
    await user.click(within(row).getByRole("button", { name: "Actions for web-2" }));
    await user.click(await screen.findByRole("menuitem", { name: "Rename" }));
    const sheet = await screen.findByRole("dialog", { name: "Rename server" });
    const field = within(sheet).getByRole("textbox", { name: "Name" }) as HTMLInputElement;
    const rename = within(sheet).getByRole("button", { name: "Rename" });
    expect(field).toHaveValue("web-2");
    await waitFor(() => expect([field.selectionStart, field.selectionEnd]).toEqual([0, 5]));
    expect(rename).toBeDisabled();

    // Typed as a hostname becomes a name: lowercase, a space or an underscore as a hyphen.
    await user.clear(field);
    await user.type(field, "WEB 1");
    expect(field).toHaveValue("web-1");
    expect(within(sheet).getByText("Another server is named web-1.")).toBeVisible();
    expect(rename).toBeDisabled();
    await user.click(within(sheet).getByRole("button", { name: "Use web-1-2" }));
    expect(field).toHaveValue("web-1-2");
    expect(within(sheet).getByText("Free")).toBeVisible();

    for (const [typed, says] of [
      ["web!", "A name has only letters, digits and hyphens. Leave out !."],
      ["web-", "Start and end it with a letter or a digit."],
      ["web--3", "Use one hyphen at a time."],
      ["a".repeat(64), "This is 64 characters, and a name has at most 63."],
    ] as const) {
      await user.clear(field);
      await user.type(field, typed);
      expect(within(sheet).getByText(says)).toBeVisible();
      expect(rename).toBeDisabled();
    }

    await user.clear(field);
    await user.type(field, "edge-2");
    await user.click(rename);
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Rename server" })).toBeNull());
    expect(renameServer).toHaveBeenCalledWith(
      expect.objectContaining({ id: "srv_2", name: "edge-2" }),
      expect.anything(),
    );
  });

  it("says where the field is what the control plane refused, as a name another server took since", async () => {
    const renameServer = vi.fn(() => {
      throw new ConnectError(
        "another server is named edge-2, so web-2 keeps its name. Choose another name",
        Code.InvalidArgument,
        {
          "dockwell-error": "invalid",
        },
      );
    });
    renderServers([web1, web2()], "/servers?closed=true", { servers: { renameServer } });
    const user = userEvent.setup();
    await user.click(within(await rowOf(/^web-2/)).getByRole("button", { name: "Actions for web-2" }));
    await user.click(await screen.findByRole("menuitem", { name: "Rename" }));
    const sheet = await screen.findByRole("dialog", { name: "Rename server" });
    const field = within(sheet).getByRole("textbox", { name: "Name" });
    await user.clear(field);
    await user.type(field, "edge-2");
    await user.click(within(sheet).getByRole("button", { name: "Rename" }));
    expect(await within(sheet).findByText(/Another server is named edge-2, so web-2 keeps its name/)).toBeVisible();
    expect(within(sheet).getByRole("button", { name: "Rename" })).toBeDisabled();
    await expectAccessible(sheet);
  });

  it("offers Rename only to whoever may rename a server", async () => {
    renderServers([web1, web2()], "/servers?closed=true", {
      auth: {
        getAuthState: () =>
          authState({
            user: { ...mira, role: Role.UNSPECIFIED },
            grants: [{ projectId: "prj_1", role: Role.DEVELOPER }],
          }),
      },
    });
    const user = userEvent.setup();
    await user.click(within(await rowOf(/^web-2/)).getByRole("button", { name: "Actions for web-2" }));
    await screen.findByRole("menuitem", { name: "Open server" });
    expect(screen.queryByRole("menuitem", { name: "Rename" })).toBeNull();
  });
});

describe("Servers, an agent older than the control plane (#1049, B1)", () => {
  it("says it under the row's state with the fleet action that upgrades it, and counts it in the summary", async () => {
    renderServers([web1, web2({ agentBuild: create(BuildInfoSchema, { version: "v0.3.9" }) })], "/servers?closed=true");
    const row = await rowOf(/^web-2/);
    await waitFor(() => expect(row.querySelector(".servers-table-agent")).not.toBeNull());
    const line = row.querySelector(".servers-table-agent") as HTMLElement;
    expect(line).toHaveTextContent("Agent v0.3.9");
    expect(within(line).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_2&action=upgrade",
    );
    const summary = screen.getByRole("region", { name: "Servers at a glance" });
    expect(within(summary).getByText("1 on an older agent").closest(".dw-status")).toHaveClass("dw-tone-warning");
    // The control server's agent is the control plane's own build: never older.
    expect((await rowOf(/^web-1/)).querySelector(".servers-table-agent")).toBeNull();
  });

  it("never calls a newer agent older (#1049's review, M2)", async () => {
    renderServers([web1, web2({ agentBuild: create(BuildInfoSchema, { version: "v0.5.0" }) })], "/servers?closed=true");
    const row = await rowOf(/^web-2/);
    expect(row.querySelector(".servers-table-agent")).toBeNull();
    expect(screen.getByRole("region", { name: "Servers at a glance" })).not.toHaveTextContent("older agent");
  });

  it("says an agent's version under a development build, with no Upgrade agent, as there's no release (#1049's review, M2)", async () => {
    renderServers(
      [web1, web2({ agentBuild: create(BuildInfoSchema, { version: "v0.3.9" }) })],
      "/servers?closed=true",
      {
        system: {
          getVersion: () =>
            create(GetVersionResponseSchema, { build: { version: "v0.4.1-0.20261203000000-abcdef123456" } }),
        },
      },
    );
    const row = await rowOf(/^web-2/);
    await waitFor(() => expect(row.querySelector(".servers-table-agent")).not.toBeNull());
    const line = row.querySelector(".servers-table-agent") as HTMLElement;
    expect(line).toHaveTextContent("Agent v0.3.9");
    expect(line.querySelector(".dw-glyph")).toBeNull();
    expect(within(line).queryByRole("link", { name: "Upgrade agent" })).toBeNull();
    expect(screen.getByRole("region", { name: "Servers at a glance" })).not.toHaveTextContent("older agent");
  });

  it("offers Upgrade agent only to someone who may plan it (#1049's review, M1)", async () => {
    renderServers(
      [web1, web2({ agentBuild: create(BuildInfoSchema, { version: "v0.3.9" }) })],
      "/servers?closed=true",
      {
        auth: { getAuthState: () => authState({ user: { ...mira, role: Role.VIEWER } }) },
      },
    );
    const row = await rowOf(/^web-2/);
    await waitFor(() => expect(row.querySelector(".servers-table-agent")).not.toBeNull());
    expect(row.querySelector(".servers-table-agent")).toHaveTextContent("Agent v0.3.9");
    expect(screen.queryByRole("link", { name: "Upgrade agent" })).toBeNull();
  });
});

describe("Servers, a row's state and its tags", () => {
  const plan = create(ChangeSchema, {
    id: "chg_uncordon",
    state: ChangeState.PLANNED,
    plan: { summary: { change: 1 }, resources: [] },
  });

  it("sets a row's role and scheduling state as tags in one style, with the way back in its menu", async () => {
    const planUncordonServer = vi.fn(() => ({ change: plan }));
    renderServers([web1, web2({ cordoned: true })], "/servers?closed=true", {
      changes: { planUncordonServer, watchChange: feed<WatchChangeResponse>().stream },
    });
    const control = await rowOf(/^web-1/);
    const cordoned = await rowOf(/^web-2/);
    // Each tag is words a person reads, in sans, under the state.
    const role = within(control).getByText("Control server");
    const state = within(cordoned).getByText("Cordoned");
    for (const tag of [role, state]) {
      expect(tag).toHaveClass("dw-tag", "dw-tag-words");
      expect(tag.parentElement).toHaveClass("servers-table-tags");
    }
    // No row grows a button the others don't have: Uncordon is in the row's menu.
    expect(within(cordoned).queryByRole("button", { name: /Uncordon/ })).toBeNull();
    const user = userEvent.setup();
    await user.click(within(cordoned).getByRole("button", { name: "Actions for web-2" }));
    expect(screen.queryByRole("menuitem", { name: "Cordon" })).toBeNull();
    await user.click(await screen.findByRole("menuitem", { name: "Uncordon" }));
    await waitFor(() =>
      expect(planUncordonServer).toHaveBeenCalledWith(
        expect.objectContaining({ serverIds: ["srv_2"] }),
        expect.anything(),
      ),
    );
  });

  it("offers Cordon in a row's menu, and Follow the drain while one drains it", async () => {
    renderServers([web1, web2({ cordoned: true, drainChangeId: "chg_drain" })], "/servers?closed=true", {
      changes: { getChange: () => ({ change: plan }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const draining = await rowOf(/^web-2/);
    expect(within(draining).getByText("Draining")).toHaveClass("dw-tag-words");
    const user = userEvent.setup();
    await user.click(within(draining).getByRole("button", { name: "Actions for web-2" }));
    expect(await screen.findByRole("menuitem", { name: "Follow the drain" })).toBeVisible();
    expect(screen.queryByRole("menuitem", { name: "Uncordon" })).toBeNull();
    await user.keyboard("{Escape}");
    await user.click(within(await rowOf(/^web-1/)).getByRole("button", { name: "Actions for web-1" }));
    expect(await screen.findByRole("menuitem", { name: "Cordon" })).toBeVisible();
  });

  it("says a server that waits for its agent is waiting, in its row, its tile and the summary, never stopped", async () => {
    renderServers([web1, web2({ connection: Connection.PENDING })], "/servers?closed=true");
    const row = await rowOf(/^web-2/);
    expect(row.querySelector(".servers-table-status .dw-status")).toHaveTextContent(/^Waiting for its agent$/);
    const summary = screen.getByRole("region", { name: "Servers at a glance" });
    expect(summary).toHaveTextContent("1 waiting for its agent");
    expect(within(summary).getByRole("button", { name: "web-2, Waiting for its agent" })).toBeVisible();
    expect(summary).not.toHaveTextContent(/stopped/i);
    expect(row).not.toHaveTextContent(/stopped/i);
  });

  it("says the same on a phone", async () => {
    onPhone();
    renderServers([web1, web2({ connection: Connection.PENDING })]);
    const list = await screen.findByRole("region", { name: "Needs attention" });
    expect(within(list).getByRole("button", { name: /web-2/ })).toHaveTextContent("web-2Waiting for its agent");
    expect(screen.getByRole("region", { name: "Servers at a glance" })).toHaveTextContent("1 waiting for its agent");
  });

  it("says the same in the inspector's pill", async () => {
    renderServers([web1, web2({ connection: Connection.PENDING })], "/servers?server=srv_2");
    const inspector = await screen.findByRole("complementary", { name: "web-2" });
    const pill = inspector.querySelector(".dw-status-pill") as HTMLElement;
    expect(pill).toHaveTextContent("Waiting for its agent");
    expect(pill).not.toHaveTextContent("Stopped");
  });

  it("offers Cordon and Drain in a row's menu only for a connected server", async () => {
    renderServers([web1, web2({ connection: Connection.PENDING })], "/servers?closed=true");
    const user = userEvent.setup();
    await user.click(within(await rowOf(/^web-2/)).getByRole("button", { name: "Actions for web-2" }));
    await screen.findByRole("menuitem", { name: "Open server" });
    expect(screen.queryByRole("menuitem", { name: "Cordon" })).toBeNull();
    expect(screen.queryByRole("menuitem", { name: "Drain" })).toBeNull();
  });

  it("offers nothing to pick with one server, as there's no fleet to act on", async () => {
    renderServers([web1]);
    const table = await screen.findByRole("table", { name: "Servers, sorted by name" });
    expect(within(table).queryByRole("checkbox")).toBeNull();
  });
});
