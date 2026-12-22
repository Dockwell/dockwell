// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError, type HandlerContext } from "@connectrpc/connect";
import {
  ChangeSchema,
  ChangeState,
  CloudCheck_State,
  Connection,
  DnsMoveDetailCode,
  DnsMovePhase,
  DnsProviderInfoSchema,
  DnsProviderMoveAction,
  DnsZoneBatchPreviewSchema,
  DockerObjectKind,
  FleetAddressReason,
  type FleetRangeConflict,
  FleetRangeConflictKind,
  HealthState,
  LinkReachProblem,
  PlanAction,
  type PlanDockerMaintenanceRequest,
  Role,
  TrafficAwaitedReason,
  TrafficBalancing,
  TrafficDnsMoveGap_Side,
  TrafficDnsMoveRenewal_Reason,
  TrafficPathSchema,
  TrafficProblem,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";

// The sheet opens over a page, so its links stand in for the router's.
vi.mock("../../lib/links", () => ({
  RouterButtonLink: ({
    to,
    params,
    search,
    children,
  }: {
    to: string;
    params?: Record<string, string>;
    search?: Record<string, string>;
    children?: ReactNode;
  }) => (
    <a
      href={
        Object.entries(params ?? {}).reduce((path, [key, value]) => path.replace(`$${key}`, value), to) +
        (search ? `?${new URLSearchParams(search).toString().replaceAll("%2C", ",")}` : "")
      }
    >
      {children}
    </a>
  ),
}));
vi.mock("@tanstack/react-router", async (actual) => ({
  ...(await actual<typeof import("@tanstack/react-router")>()),
  Link: ({
    to,
    params,
    children,
    className,
  }: {
    to: string;
    params?: Record<string, string>;
    children?: ReactNode;
    className?: string;
  }) => (
    <a
      href={Object.entries(params ?? {}).reduce((path, [key, value]) => path.replace(`$${key}`, value), to)}
      className={className}
    >
      {children}
    </a>
  ),
}));

import { activateLocale } from "../../app/i18n";
import { authState, mira } from "../../test/auth";
import { feed, quietWatch, renderWithApi, version } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { ChangeSheetProvider } from "../changes/ChangeSheet";
import { FleetProvider } from "../servers/useFleet";
import { removeCommand } from "./replicaProblem";
import { TrafficPathSheet, TrafficPathView } from "./TrafficPath";

const kept = {
  domain: "app.example.com",
  mesh: true,
  balancing: TrafficBalancing.LEAST_CONNECTIONS,
  probeSeconds: 2,
  drainSeconds: 30,
  entry: {
    provider: "cloudflare",
    zone: "example.com",
    ttl: 60,
    records: [
      { type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "web-1" },
      { type: "A", address: "192.0.2.2", serverId: "srv_2", serverName: "web-2" },
      { type: "A", address: "192.0.2.3", serverId: "srv_3", serverName: "web-3", withdrawn: true },
    ],
  },
  ingress: [
    { serverId: "srv_1", serverName: "web-1", region: "eu", healthy: true, share: 0.6 },
    {
      serverId: "srv_2",
      serverName: "web-2",
      region: "eu",
      healthy: true,
      share: 0.4,
      problem: TrafficProblem.REMOTES_CLOSED,
    },
    {
      serverId: "srv_3",
      serverName: "web-3",
      region: "us",
      healthy: false,
      problem: TrafficProblem.NOT_SERVING,
    },
  ],
  routes: [{ path: "", service: "shop", serviceId: "svc_1", environment: "production", project: "default" }],
  replicas: [
    {
      service: "shop",
      serverId: "srv_1",
      serverName: "web-1",
      health: HealthState.HEALTHY,
      share: 0.5,
      reachable: true,
    },
    {
      service: "shop",
      serverId: "srv_2",
      serverName: "web-2",
      health: HealthState.HEALTHY,
      share: 0.5,
      reachable: true,
      fleetAddressProblem: "Update the agent on web-2 to check its replicas",
    },
    {
      service: "shop",
      serverId: "srv_3",
      serverName: "web-3",
      health: HealthState.HEALTHY,
      draining: true,
      reachable: true,
    },
  ],
};

describe("a fleet domain's traffic path", () => {
  it("shows a retained Hetzner entry separately from the direct DNS carrying traffic", async () => {
    const path = {
      ...kept,
      pendingCloudEntry: { provider: "hetzner", removalPending: true, cleanupNeeded: true },
    };
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path }) },
      servers: { listHetznerOptions: () => ({ connected: true }) },
    });
    const dns = await screen.findByRole("listitem", { name: "DNS" });
    expect(within(dns).getByText("Hetzner Cloud entry needs cleanup")).toBeInTheDocument();
    expect(within(dns).getByText("A 192.0.2.1")).toBeInTheDocument();
    expect(within(dns).queryByText("Hetzner load balancer")).not.toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "Review entry removal" })).toBeInTheDocument();
  });

  // ADR 0138, section 8, part b: a domain served from one server has no fleet entry to choose.
  it.each([
    { oneServer: false, offered: true },
    { oneServer: true, offered: false },
  ])("offers a Hetzner entry only to a fleet domain (one server: $oneServer)", async ({ oneServer, offered }) => {
    const path = { ...kept, oneServer };
    const listHetznerOptions = vi.fn(() => ({ connected: true }));
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
      domains: { getTrafficPath: () => ({ path }) },
      servers: { listHetznerOptions },
    });
    await screen.findByRole("listitem", { name: "DNS" });
    if (offered) expect(await screen.findByRole("button", { name: "Choose Hetzner entry" })).toBeVisible();
    else {
      // Once Hetzner Cloud reads as connected, the button would show at once.
      await waitFor(() => expect(listHetznerOptions).toHaveBeenCalled());
      await new Promise((resolve) => setTimeout(resolve, 50));
      expect(screen.queryByRole("button", { name: "Choose Hetzner entry" })).toBeNull();
    }
  });

  it("shows the direct IPv6 addresses alongside the Hetzner floating IPv4 address", async () => {
    const path = {
      ...kept,
      cloudEntry: { provider: "hetzner", floatingIp: true, addresses: ["192.0.2.9"] },
      entry: {
        ...kept.entry,
        records: [{ type: "AAAA", address: "2001:db8::1", serverId: "srv_1", serverName: "web-1" }],
      },
    };
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path }) },
    });
    const dns = await screen.findByRole("listitem", { name: "DNS" });
    expect(within(dns).getByText("192.0.2.9")).toBeInTheDocument();
    expect(within(dns).getByText("2001:db8::1")).toBeInTheDocument();
  });

  it("distinguishes a record left with its owner from an unhealthy server", async () => {
    const path = {
      ...kept,
      entry: {
        ...kept.entry,
        records: kept.entry.records.map((r) => ({ ...r, externallyEdited: r.serverId === "srv_1" })),
      },
    };
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
      services: {
        listServices: () => ({
          services: [{ id: "svc_1", resource: { kind: "service", scope: "env_1", name: "shop" } }],
        }),
      },
      domains: {
        getTrafficPath: () => ({ path }),
        listDomains: () => ({ domains: [] }),
        listDnsProviders: () => ({ providers: [] }),
      },
    });
    const dns = await screen.findByRole("listitem", { name: "DNS" });
    expect(within(dns).getByText("Changed outside Dockwell")).toBeVisible();
    expect(within(dns).getByText("Out while web-3 is unhealthy")).toBeVisible();
    await userEvent.click(await within(dns).findByRole("button", { name: "Review takeover" }));
    const review = await screen.findByRole("dialog", { name: "Add a domain to shop" });
    expect(within(review).getByDisplayValue(path.domain)).toBeVisible();
  });

  it("shows its records, its ingress servers, its route and its replicas", async () => {
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path: kept }) },
    });
    const dns = await screen.findByRole("listitem", { name: "DNS" });
    expect(within(dns).getByText("Cloudflare, zone example.com")).toBeInTheDocument();
    expect(within(dns).getByText("A 192.0.2.3")).toHaveClass("traffic-withdrawn");
    expect(within(dns).getByText("Out while web-3 is unhealthy")).toBeInTheDocument();
    expect(within(dns).queryByText(/AAAA records follow the IPv4 check/)).not.toBeInTheDocument();

    const ingress = screen.getByRole("listitem", { name: "Ingress" });
    expect(within(ingress).getByText("2 of 3 serving")).toBeInTheDocument();
    expect(within(ingress).getByText("60% of requests")).toBeInTheDocument();
    expect(within(ingress).getByText("It doesn't answer for the domain with its certificate")).toBeInTheDocument();
    // web-2 serves from its own replicas while it can't reach the others.
    expect(within(ingress).getByText("40% of requests")).toBeInTheDocument();
    expect(within(ingress).getByText("It can't reach replicas on other servers")).toBeInTheDocument();

    const route = screen.getByRole("listitem", { name: "Route" });
    expect(within(route).getByRole("link", { name: "shop" })).toHaveAttribute("href", "/apps/svc_1");

    const replicas = screen.getByRole("listitem", { name: "Replicas" });
    // One app's replicas need no heading of their own: the route names it.
    expect(within(replicas).queryByRole("heading", { name: "shop" })).not.toBeInTheDocument();
    expect(within(replicas).getByText("2 of 3 taking traffic · 1 needs attention")).toBeInTheDocument();
    expect(within(replicas).getAllByText("50% of requests")).toHaveLength(2);
    expect(within(replicas).getByText("Update the agent on web-2 to check its replicas")).toBeInTheDocument();
    expect(within(replicas).getByText("Draining")).toBeInTheDocument();
    expect(screen.getByText("30 s before a replica stops")).toBeInTheDocument();
    expect(screen.getByText("Connects every 2 s")).toBeInTheDocument();
    expect(screen.getByText("The fewest connections, in the same region first")).toBeInTheDocument();
    expect(screen.queryByText("Each server sends to its own replicas")).not.toBeInTheDocument();
  });

  it("says when each server was last shown to serve, by family, and why not (ADR 0147)", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-12-21T09:00:10Z"));
    try {
      const shown = {
        ...kept,
        ingress: kept.ingress.map((i, n) =>
          n === 0
            ? {
                ...i,
                provenIpv4At: timestampFromDate(new Date("2026-12-21T09:00:06Z")),
                unprovenReason: "No look over IPv6 from here",
              }
            : i,
        ),
      };
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path: shown }) },
      });
      const ingress = await screen.findByRole("listitem", { name: "Ingress" });
      expect(
        within(ingress).getByText("Shown serving over IPv4 4 s ago · Not shown over IPv6: no look over IPv6 from here"),
      ).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it("tells passing HTTPS checks apart from proof where DNS isn't known to send visitors there (ADR 0147)", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-12-21T09:00:10Z"));
    try {
      const checked = {
        ...kept,
        ingress: kept.ingress.map((i, n) =>
          n === 0
            ? {
                ...i,
                provenIpv4At: timestampFromDate(new Date("2026-12-21T09:00:06Z")),
                unprovenReason: "Dockwell doesn't read this domain's DNS",
              }
            : i,
        ),
      };
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path: checked }) },
      });
      const ingress = await screen.findByRole("listitem", { name: "Ingress" });
      const line = within(ingress).getByText(
        "Answered HTTPS checks over IPv4 4 s ago · Not proven: Dockwell doesn't read this domain's DNS",
      );
      expect(line).toHaveAttribute("data-proof", "checked");
      expect(within(ingress).queryByText(/Shown serving/)).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows a change the fleet guard refused, and plans taking its servers off again (ADR 0147)", async () => {
    const user = userEvent.setup();
    const planFleet = vi.fn(() => ({
      change: create(ChangeSchema, {
        id: "chg_off",
        summary: "Serve app.example.com from web-1 and web-2",
        state: ChangeState.PLANNED,
        plan: { fingerprint: "fp_1" },
      }),
    }));
    const refused = {
      ...kept,
      environmentId: "env_prod",
      refusedChange: "Roll back Serve app.example.com from every server",
      refusedReason: "No other server is shown to serve app.example.com over IPv4.",
      refusedServerIds: ["srv_3"],
    };
    renderWithApi(
      <ChangeSheetProvider>
        <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
      </ChangeSheetProvider>,
      { domains: { getTrafficPath: () => ({ path: refused }), planFleetDomain: planFleet } },
    );
    const ingress = await screen.findByRole("listitem", { name: "Ingress" });
    expect(within(ingress).getByText("Refused: Roll back Serve app.example.com from every server")).toBeInTheDocument();
    expect(
      within(ingress).getByText("No other server is shown to serve app.example.com over IPv4."),
    ).toBeInTheDocument();
    await user.click(within(ingress).getByRole("button", { name: "Take web-3 off again" }));
    await waitFor(() => {
      expect(planFleet).toHaveBeenCalledWith(
        expect.objectContaining({ domain: "app.example.com", fleet: true, serverIds: ["srv_1", "srv_2"] }),
        expect.anything(),
      );
    });
  });

  it("words a refusal from its code and its change title, and keeps the control plane's text for an older one", async () => {
    const show = async (refusal: object, step = "Ingress") => {
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        { domains: { getTrafficPath: () => ({ path: { ...kept, environmentId: "env_prod", ...refusal } }) } },
      );
      return within(await screen.findByRole("listitem", { name: step }));
    };
    await activateLocale("zh-CN");
    try {
      const withCode = await show(
        {
          refusedChange: "Roll back Serve app.example.com from every server",
          refusedReason: "No other server is shown to serve app.example.com over IPv4.",
          refusedGap: { reason: "not_shown", family: 4 },
          refusedServerIds: ["srv_3"],
        },
        "入口",
      );
      expect(withCode.getByText("过去 15 秒内没有其他服务器连续两次通过检查。")).toBeInTheDocument();
      expect(withCode.queryByText(/No other server/)).not.toBeInTheDocument();
      expect(withCode.queryByText(/Roll back|Serve app/)).not.toBeInTheDocument();
    } finally {
      await activateLocale("en");
    }
  });

  it("says the control plane's own text for a refusal without a code or with an unknown one", async () => {
    for (const refusedGap of [undefined, { reason: "from_the_future", family: 4 }]) {
      const { unmount } = renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: {
            getTrafficPath: () => ({
              path: {
                ...kept,
                environmentId: "env_prod",
                refusedChange: "Something typed by hand",
                refusedReason: "No other server is shown to serve app.example.com over IPv4.",
                refusedGap,
                refusedServerIds: ["srv_3"],
              },
            }),
          },
        },
      );
      const ingress = await screen.findByRole("listitem", { name: "Ingress" });
      expect(within(ingress).getByText("Refused: Something typed by hand")).toBeInTheDocument();
      expect(
        within(ingress).getByText("No other server is shown to serve app.example.com over IPv4."),
      ).toBeInTheDocument();
      unmount();
    }
  });

  describe("in a fleet with servers in every state", () => {
    const two = {
      ...kept,
      entry: {
        ...kept.entry,
        records: [
          ...kept.entry.records,
          { type: "A", address: "192.0.2.6", serverId: "srv_6", serverName: "web-6", withdrawn: true },
        ],
      },
      ingress: [
        ...kept.ingress,
        { serverId: "srv_4", serverName: "cache-1", healthy: false, problem: TrafficProblem.OLD_AGENT },
        { serverId: "srv_6", serverName: "web-6", healthy: false, stale: true, problem: TrafficProblem.OFFLINE },
        // The control plane says waiting for one whose agent never connected (#1049, A2).
        { serverId: "srv_7", serverName: "web-7", healthy: false, stale: true, problem: TrafficProblem.WAITING_AGENT },
      ],
      routes: [...kept.routes, { path: "/api", service: "shop-api", environment: "production", project: "default" }],
      replicas: [
        ...kept.replicas,
        {
          service: "shop-api",
          serverId: "srv_1",
          serverName: "web-1",
          health: HealthState.HEALTHY,
          share: 0.2,
          reachable: true,
          fleetAddressProblem:
            "Fleet replica addresses need cgroup v2. Enable cgroup v2 and restart the Dockwell service",
          fleetAddressReason: FleetAddressReason.CGROUP_V1,
        },
        {
          service: "shop-api",
          serverId: "srv_4",
          serverName: "cache-1",
          health: HealthState.UNKNOWN,
          reachable: true,
          fleetAddressProblem: "Update the agent on cache-1 to check its replicas",
        },
        {
          service: "shop-api",
          serverId: "srv_5",
          serverName: "edge-5",
          health: HealthState.HEALTHY,
          share: 0.1,
          reachable: true,
          fleetAddressProblem: "Update the agent on edge-5 to check its replicas",
          fleetAddressReason: FleetAddressReason.AGENT_OUTDATED,
          agentOutdated: true,
        },
        {
          service: "shop-api",
          serverId: "srv_8",
          serverName: "edge-8",
          health: HealthState.HEALTHY,
          share: 0.1,
          reachable: true,
          fleetAddressProblem:
            "The replica's fleet address has not answered. Check its private network path and that the app listens on all IPv4 addresses",
          fleetAddressReason: FleetAddressReason.NOT_ANSWERING,
        },
        {
          service: "shop-api",
          serverId: "srv_6",
          serverName: "web-6",
          health: HealthState.UNHEALTHY,
          share: 0,
          reachable: true,
        },
      ],
    };
    // web-6 has gone quiet, web-7 joined and its agent hasn't connected, and edge-5's agent is behind.
    const fleet = async function* (req: unknown, ctx: HandlerContext) {
      yield changed(aServer({ id: "srv_1", name: "web-1", agentBuild: { version: "v0.4.0" } }));
      yield changed(aServer({ id: "srv_5", name: "edge-5", agentBuild: { version: "v0.3.9" } }));
      yield changed(aServer({ id: "srv_8", name: "edge-8", agentBuild: { version: "v0.3.9" } }));
      yield changed(aServer({ id: "srv_6", name: "web-6", connection: Connection.UNREACHABLE }));
      yield changed(aServer({ id: "srv_7", name: "web-7", connection: Connection.PENDING }));
      yield snapshotComplete;
      yield* quietWatch(req, ctx);
    };
    const open = (auth = authState()) =>
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path: two }) },
        servers: { watchServers: fleet },
        auth: { getAuthState: () => auth },
        system: { getVersion: version },
      });

    it("names each app above its replicas, and each server's state as Servers says it", async () => {
      open();
      const ingress = await screen.findByRole("listitem", { name: "Ingress" });
      expect(within(ingress).getByText("Its agent is outdated, so it doesn't serve the domain")).toBeInTheDocument();
      // Down, or waiting for its agent, in the word Servers has for it, with the command that starts its agent (#1049).
      const away = (await within(ingress).findByText("Down")).closest("li") as HTMLElement;
      expect(within(away).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
      const waiting = (await within(ingress).findByText("Waiting for its agent")).closest("li") as HTMLElement;
      expect(within(waiting).getByRole("button", { name: "Copy the start command" })).toBeVisible();
      expect(ingress).not.toHaveTextContent("It's down");
      expect(within(ingress).getByRole("link", { name: "cache-1" })).toHaveAttribute("href", "/servers/srv_4");
      const dns = screen.getByRole("listitem", { name: "DNS" });
      expect(await within(dns).findByText("Out while web-6 is down")).toBeInTheDocument();
      expect(within(dns).getByText("Out while web-3 is unhealthy")).toBeInTheDocument();

      const replicas = screen.getByRole("listitem", { name: "Replicas" });
      expect(within(replicas).getByText("3 of 8 taking traffic · 5 need attention")).toBeInTheDocument();
      const shop = within(replicas).getByRole("region", { name: "shop" });
      expect(within(shop).getAllByRole("listitem")).toHaveLength(3);
      const api = within(replicas).getByRole("region", { name: "shop-api" });
      expect(within(api).getByRole("heading", { name: "shop-api" })).toBeInTheDocument();
      expect(within(api).getByRole("link", { name: "web-1" })).toHaveAttribute("href", "/servers/srv_1");
      // web-1's cgroup v1 holds for every replica there, so Replicas says it once, for web-1.
      const wide = within(replicas)
        .getByText(/runs cgroup v1/)
        .closest(".traffic-problem") as HTMLElement;
      expect(wide).toHaveClass("dw-tone-warning");
      expect(wide).toHaveTextContent("web-1 runs cgroup v1, so its replicas are reached by their Docker addresses");
      expect(within(api).queryByText(/cgroup v1/)).not.toBeInTheDocument();
      // A replica that's down or unknown takes no share of requests, and down/waiting servers use the shared server state (F9).
      const down = within(api).getByRole("link", { name: "web-6" }).closest("li") as HTMLElement;
      expect(down).not.toHaveTextContent("of requests");
      expect(within(down).getByText("Down")).toBeInTheDocument();
      expect(within(down).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
      const unknown = within(api).getByRole("link", { name: "cache-1" }).closest("li") as HTMLElement;
      expect(unknown).not.toHaveTextContent("of requests");
    });

    it("shows shared Down, Waiting, and Held out states on replica rows without claiming Its own server alone reaches it (F9)", async () => {
      const mixedPath = {
        ...kept,
        mesh: true,
        replicas: [
          {
            service: "shop",
            serverId: "srv_1",
            serverName: "web-1",
            health: HealthState.HEALTHY,
            share: 0.5,
            reachable: true,
          },
          {
            service: "shop",
            serverId: "srv_3",
            serverName: "web-3",
            health: HealthState.UNHEALTHY,
            share: 0,
            reachable: false,
          },
          {
            service: "shop",
            serverId: "srv_6",
            serverName: "web-6",
            health: HealthState.NOT_RUNNING,
            share: 0,
            reachable: false,
          },
          {
            service: "shop",
            serverId: "srv_7",
            serverName: "web-7",
            health: HealthState.UNKNOWN,
            share: 0,
            reachable: false,
          },
        ],
      };
      const mixedFleet = async function* (req: unknown, ctx: HandlerContext) {
        yield changed(aServer({ id: "srv_1", name: "web-1" }));
        yield changed(aServer({ id: "srv_3", name: "web-3" }));
        yield changed(
          aServer({
            id: "srv_6",
            name: "web-6",
            connection: Connection.UNREACHABLE,
            lastSeenTime: timestampFromDate(new Date(Date.now() - 4 * 60_000)),
          }),
        );
        yield changed(aServer({ id: "srv_7", name: "web-7", connection: Connection.PENDING }));
        yield snapshotComplete;
        yield* quietWatch(req, ctx);
      };
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path: mixedPath }) },
        servers: { watchServers: mixedFleet },
        auth: { getAuthState: () => authState() },
        system: { getVersion: version },
      });
      const replicas = await screen.findByRole("listitem", { name: "Replicas" });
      expect(within(replicas).getByText("1 of 4 taking traffic")).toBeInTheDocument();

      const heldOut = within(replicas).getByRole("link", { name: "web-3" }).closest("li") as HTMLElement;
      expect(heldOut.querySelector(".dw-status")).toHaveClass("dw-tone-warning");
      expect(within(heldOut).getByText("Held out · failing health check")).toBeInTheDocument();
      expect(heldOut).not.toHaveTextContent("Its own server alone reaches it");

      const downRow = within(replicas).getByRole("link", { name: "web-6" }).closest("li") as HTMLElement;
      await within(downRow).findByText(/Down · Last heard/);
      expect(downRow.querySelector(".dw-status")).toHaveClass("dw-tone-critical");
      expect(within(downRow).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
      expect(downRow).not.toHaveTextContent("Its own server alone reaches it");

      const waitingRow = within(replicas).getByRole("link", { name: "web-7" }).closest("li") as HTMLElement;
      await within(waitingRow).findByText("Waiting for its agent");
      expect(waitingRow.querySelector(".dw-status")).toHaveClass("dw-tone-idle");
      expect(within(waitingRow).getByRole("button", { name: "Copy the start command" })).toBeVisible();
      expect(waitingRow).not.toHaveTextContent("Its own server alone reaches it");
    });

    it("overlays live WatchServers state on IngressRow, serving count, and awaited rows (F12)", async () => {
      const watch = feed<import("@dockwell/api").WatchServersResponse>();
      const livePath = {
        ...kept,
        ingress: [
          { serverId: "srv_1", serverName: "web-1", region: "eu", healthy: true, share: 0.6 },
          { serverId: "srv_2", serverName: "web-2", region: "eu", healthy: true, share: 0.4 },
        ],
        awaiting: [
          { serverId: "srv_3", serverName: "web-3", reason: TrafficAwaitedReason.READY },
          { serverId: "srv_4", serverName: "web-4", reason: TrafficAwaitedReason.OLD_AGENT },
        ],
      };
      watch.push(
        changed(aServer({ id: "srv_1", name: "web-1", connection: Connection.CONNECTED })),
        changed(aServer({ id: "srv_2", name: "web-2", connection: Connection.CONNECTED })),
        changed(aServer({ id: "srv_3", name: "web-3", connection: Connection.CONNECTED })),
        changed(aServer({ id: "srv_4", name: "web-4", connection: Connection.CONNECTED })),
        snapshotComplete,
      );
      renderWithApi(
        <FleetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </FleetProvider>,
        {
          domains: { getTrafficPath: () => ({ path: livePath }) },
          servers: { watchServers: watch.stream },
          auth: { getAuthState: () => authState() },
          system: { getVersion: version },
        },
      );

      const ingress = await screen.findByRole("listitem", { name: "Ingress" });
      await within(ingress).findByText("2 of 2 serving");
      expect(within(ingress).getByText("60% of requests")).toBeVisible();
      expect(within(ingress).getByText("40% of requests")).toBeVisible();
      expect(within(ingress).getByText("Back · added within a minute")).toBeVisible();
      expect(within(ingress).getByText("Back · its agent is too old to serve app.example.com")).toBeVisible();

      // web-2 drops offline, web-1 becomes waiting, web-3 (READY) drops offline, web-4 (OLD_AGENT) becomes waiting.
      watch.push(
        changed(
          aServer({
            id: "srv_2",
            name: "web-2",
            connection: Connection.UNREACHABLE,
            lastSeenTime: timestampFromDate(new Date(Date.now() - 3 * 60_000)),
          }),
        ),
        changed(aServer({ id: "srv_1", name: "web-1", connection: Connection.PENDING })),
        changed(
          aServer({
            id: "srv_3",
            name: "web-3",
            connection: Connection.UNREACHABLE,
            lastSeenTime: timestampFromDate(new Date(Date.now() - 5 * 60_000)),
          }),
        ),
        changed(aServer({ id: "srv_4", name: "web-4", connection: Connection.PENDING })),
      );

      await within(ingress).findByText("0 of 2 serving");
      expect(within(ingress).queryByText("60% of requests")).not.toBeInTheDocument();
      expect(within(ingress).queryByText("40% of requests")).not.toBeInTheDocument();

      const row2 = within(ingress).getByRole("link", { name: "web-2" }).closest("li") as HTMLElement;
      expect(within(row2).getByText(/Down · Last heard/)).toBeVisible();
      expect(within(row2).getByRole("button", { name: "Copy the restart command" })).toBeVisible();

      const row1 = within(ingress).getByRole("link", { name: "web-1" }).closest("li") as HTMLElement;
      expect(within(row1).getByText("Waiting for its agent")).toBeVisible();
      expect(within(row1).getByRole("button", { name: "Copy the start command" })).toBeVisible();

      const row3 = within(ingress).getByRole("link", { name: "web-3" }).closest("li") as HTMLElement;
      expect(within(row3).getByText(/Down · Last heard .* · added when it's back/)).toBeVisible();
      expect(within(row3).getByRole("button", { name: "Copy the restart command" })).toBeVisible();

      const row4 = within(ingress).getByRole("link", { name: "web-4" }).closest("li") as HTMLElement;
      expect(within(row4).getByText("Waiting for its agent · added when it connects")).toBeVisible();
      expect(within(row4).getByRole("button", { name: "Copy the start command" })).toBeVisible();
      expect(within(row4).queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();

      // L5: a server with Connection.UNSPECIFIED (a live kind) and cached OFFLINE problem still reads Down,
      // not its live word, because useIngressLook checks serverStateKind !== "live".
      const unspecifiedPath = {
        ...kept,
        ingress: [
          { serverId: "srv_9", serverName: "web-9", region: "eu", healthy: false, problem: TrafficProblem.OFFLINE },
        ],
      };
      const watchUnspecified = feed<import("@dockwell/api").WatchServersResponse>();
      watchUnspecified.push(
        changed(aServer({ id: "srv_9", name: "web-9", connection: Connection.UNSPECIFIED })),
        snapshotComplete,
      );
      renderWithApi(
        <FleetProvider>
          <TrafficPathSheet domain="unspecified.example.com" onClose={() => {}} />
        </FleetProvider>,
        {
          domains: { getTrafficPath: () => ({ path: unspecifiedPath }) },
          servers: { watchServers: watchUnspecified.stream },
          auth: { getAuthState: () => authState() },
          system: { getVersion: version },
        },
      );
      const unspecifiedRow = (await screen.findByRole("link", { name: "web-9" })).closest("li") as HTMLElement;
      expect(within(unspecifiedRow).getByText("Down")).toBeVisible();
      expect(within(unspecifiedRow).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    });

    it("hides stale share bars and shows Not taking traffic with matching reason and action for unreachable replicas (#1106)", async () => {
      const user = userEvent.setup();
      let plannedMesh = false;
      const change = create(ChangeSchema, {
        id: "chg_mesh",
        state: ChangeState.PLANNED,
        plan: {
          summary: { change: 1 },
          resources: [{ id: "mesh", resource: { kind: "fleet.mesh", name: "mesh" }, action: PlanAction.UPDATE }],
        },
      });
      const staleSharePath = {
        ...kept,
        mesh: true,
        ingress: [{ serverId: "srv_1", serverName: "web-1", region: "eu", healthy: true, share: 1 }],
        replicas: [
          {
            service: "shop",
            serverId: "srv_1",
            serverName: "web-1",
            health: HealthState.HEALTHY,
            share: 0.65,
            reachable: true,
          },
          // Healthy non-ingress replica unreachable over mesh, carrying a stale sampled share > 0.
          {
            service: "shop",
            serverId: "srv_2",
            serverName: "web-2",
            health: HealthState.HEALTHY,
            share: 0.35,
            reachable: false,
          },
          // Healthy non-ingress replica unreachable with a range conflict and stale share > 0.
          {
            service: "shop",
            serverId: "srv_3",
            serverName: "web-3",
            health: HealthState.HEALTHY,
            share: 0.25,
            reachable: false,
            fleetAddressProblem: "range conflict",
            fleetAddressReason: FleetAddressReason.RANGE_CONFLICT,
            rangeConflict: { range: "10.200.3.0/24", kind: FleetRangeConflictKind.UNSPECIFIED, name: "" },
          },
        ],
      };
      const { unmount } = renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: { getTrafficPath: () => ({ path: staleSharePath }) },
          changes: {
            planServerMesh: () => {
              plannedMesh = true;
              return { change };
            },
          },
          auth: { getAuthState: () => authState() },
          system: { getVersion: version },
        },
      );

      const replicas = await screen.findByRole("listitem", { name: "Replicas" });
      // L4: Replicas header counts replicas taking traffic (1 of 3), matching the app page rather than 3 of 3 healthy.
      expect(within(replicas).getByText("1 of 3 taking traffic · 1 needs attention")).toBeVisible();
      const replicaList = replicas.querySelector(".traffic-replicas") as HTMLElement;
      const row1 = within(replicaList).getByRole("link", { name: "web-1" }).closest("li") as HTMLElement;
      expect(within(row1).getByText("65% of requests")).toBeVisible();

      const row2 = within(replicaList).getByRole("link", { name: "web-2" }).closest("li") as HTMLElement;
      expect(row2).not.toHaveTextContent("35% of requests");
      expect(within(row2).getByText("Not taking traffic")).toBeVisible();
      expect(within(row2).getByText("Its own server alone reaches it")).toBeVisible();
      await user.click(within(row2).getByRole("button", { name: "Review network plan" }));
      expect(plannedMesh).toBe(true);

      const row3 = within(replicaList).getByRole("link", { name: "web-3" }).closest("li") as HTMLElement;
      expect(row3).not.toHaveTextContent("25% of requests");
      expect(within(row3).getByText("Not taking traffic")).toBeVisible();
      expect(within(row3).getByText("Its own server alone reaches it")).toBeVisible();
      // Server-wide conflict is already shown above, so no redundant Review network plan button.
      expect(within(row3).queryByRole("button", { name: "Review network plan" })).not.toBeInTheDocument();
      unmount();

      // When every ingress is REMOTES_CLOSED, a remote reachable replica with stale share shows Not taking traffic.
      const blockedPath = {
        ...kept,
        mesh: true,
        ingress: [
          {
            serverId: "srv_1",
            serverName: "web-1",
            region: "eu",
            healthy: true,
            problem: TrafficProblem.REMOTES_CLOSED,
            share: 1,
          },
        ],
        replicas: [
          {
            service: "shop",
            serverId: "srv_1",
            serverName: "web-1",
            health: HealthState.HEALTHY,
            share: 0.6,
            reachable: true,
          },
          {
            service: "shop",
            serverId: "srv_2",
            serverName: "web-2",
            health: HealthState.HEALTHY,
            share: 0.4,
            reachable: true,
          },
        ],
      };
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path: blockedPath }) },
      });
      const replicas2 = await screen.findByRole("listitem", { name: "Replicas" });
      const blockedRow = within(replicas2).getByRole("link", { name: "web-2" }).closest("li") as HTMLElement;
      expect(blockedRow).not.toHaveTextContent("40% of requests");
      expect(within(blockedRow).getByText("Not taking traffic")).toBeVisible();
      expect(within(blockedRow).getByText("No ingress server can reach it")).toBeVisible();
    });

    it("offers to update an agent where that's the fix and it's known to be behind", async () => {
      open();
      const ingress = await screen.findByRole("listitem", { name: "Ingress" });
      expect(within(ingress).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
        "href",
        "/fleet-actions?servers=srv_4&action=upgrade",
      );
      const api = within(screen.getByRole("listitem", { name: "Replicas" })).getByRole("region", { name: "shop-api" });
      // cache-1 is an ingress too old to serve the domain; edge-5's agent is too old to check its replicas.
      const row = (name: string) => within(api).getByRole("link", { name }).closest("li") as HTMLElement;
      // cache-1's own words have no code, so its row offers nothing: its Ingress row has the update.
      expect(within(row("cache-1")).getByText("Update the agent on cache-1 to check its replicas")).toBeInTheDocument();
      expect(within(row("cache-1")).queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
      // edge-5's agent is too old for every replica there, so Replicas says it once, for edge-5, with the update.
      const replicas = screen.getByRole("listitem", { name: "Replicas" });
      const wide = (await within(replicas).findByText(/agent is too old to check its replicas/)).closest(
        "li",
      ) as HTMLElement;
      expect(wide).toHaveTextContent(/^edge-5's agent is too old to check its replicas/);
      expect(within(wide).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
        "href",
        "/fleet-actions?servers=srv_5&action=upgrade",
      );
      // Its row says nothing of it, and the agent's ask to update it by hand shows nowhere.
      expect(row("edge-5")).not.toHaveTextContent("too old");
      expect(within(row("edge-5")).queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
      expect(screen.queryByText("Update the agent on edge-5 to check its replicas")).not.toBeInTheDocument();
      // web-1's agent is the control plane's version: cgroup v2 is its fix, not an update.
      expect(within(row("web-1")).queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
      // edge-8's agent is behind too, but its problem is the network: an update doesn't fix that.
      expect(within(row("edge-8")).queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
    });

    it("offers no update to someone who can't open a server's updates", async () => {
      open(authState({ user: { ...mira, role: Role.VIEWER } }));
      const ingress = await screen.findByRole("listitem", { name: "Ingress" });
      await within(ingress).findByText("Down");
      expect(screen.queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
      // With no button to do it, the words say what fixes it.
      const wide = screen.getByText(/agent is too old to check its replicas/).closest("li") as HTMLElement;
      expect(wide).toHaveTextContent(/^edge-5's agent is too old to check its replicas\. Updating it fixes this$/);
    });
  });

  // Each code the control plane gives a replica's fleet address problem has the panel's own words,
  // in every language, with the one action that fixes it (#1039).
  describe("words each fleet address problem by its code", () => {
    const docs = "https://github.com/Dockwell/dockwell/blob/main/docs/fleet.md";
    const cases: {
      reason: FleetAddressReason;
      /** What the agent said, where it isn't "What the agent said". */
      problem?: string;
      words: string;
      action?: [name: string, href: string];
    }[] = [
      {
        reason: FleetAddressReason.FENCE_UNVERIFIED,
        words: "The server can't verify the drain fence, so the drain waits",
        action: ["How to check the drain fence", `${docs}#check-the-drain-fence`],
      },
      {
        reason: FleetAddressReason.NOT_ANSWERING,
        words: "Its fleet address doesn't answer. Make the app listen on every address, not only its Docker one",
        action: ["Open app", "/apps/svc_1"],
      },
      {
        reason: FleetAddressReason.DOCKER_ADDRESS_HELD,
        words: "An ingress still reaches this replica by its Docker address while it moves to its fleet address",
      },
      {
        reason: FleetAddressReason.ENDPOINTS_CHANGED,
        words: "Its Docker endpoints changed during the drain. The drain goes on once the fence catches up",
      },
      // A code this panel doesn't know, as from a newer control plane, keeps the words it came with.
      { reason: 99 as FleetAddressReason, words: "What the agent said" },
      // As does a problem with none, as from an older agent.
      { reason: FleetAddressReason.UNSPECIFIED, words: "What the agent said" },
      // Words the agent starts lowercase, as an older agent's range conflict, start a line with a capital.
      {
        reason: FleetAddressReason.UNSPECIFIED,
        problem: "fleet range 10.233.255.192/26 conflicts with Docker network shop",
        words: "Fleet range 10.233.255.192/26 conflicts with Docker network shop",
      },
    ];
    const render = (reason: FleetAddressReason, problem = "What the agent said") => {
      const replica = {
        ...kept.replicas[1],
        fleetAddressProblem: problem,
        fleetAddressReason: reason,
        agentOutdated: reason === FleetAddressReason.AGENT_OUTDATED,
      };
      const path = { ...kept, replicas: [kept.replicas[0], replica] } as typeof kept;
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path }) },
        system: { getVersion: version },
      });
    };
    // A code from the server's agent holds for every replica there, so it's said once, for the server.
    it.each([
      {
        reason: FleetAddressReason.AGENT_OUTDATED,
        words: "web-2's agent is too old to check its replicas",
        action: ["Upgrade agent", "/fleet-actions?servers=srv_2&action=upgrade"],
      },
      {
        reason: FleetAddressReason.CGROUP_V1,
        words: "web-2 runs cgroup v1, so its replicas are reached by their Docker addresses",
        action: ["How to enable cgroup v2", `${docs}#enable-cgroup-v2`],
      },
      {
        reason: FleetAddressReason.NO_AGENT_CGROUP,
        words: "The agent on web-2 shares its cgroup, so its replicas are reached by their Docker addresses",
        action: ["How to give the agent its own cgroup", `${docs}#run-the-agent-in-its-own-cgroup`],
      },
      {
        reason: FleetAddressReason.SOCKET_MATCHING,
        words:
          "The kernel on web-2 can't match sockets by cgroup, so its replicas are reached by their Docker addresses",
        action: ["How to enable socket matching", `${docs}#let-the-kernel-match-fleet-sockets`],
      },
      {
        reason: FleetAddressReason.NETWORK_PRIVILEGES,
        words: "The agent on web-2 lacks the network privileges to set up fleet addresses",
        action: ["How to give it network privileges", `${docs}#give-the-agent-its-network-privileges`],
      },
    ])("server-wide code $reason", async ({ reason, words, action: [name, href] }) => {
      // Two apps' replicas on web-2, each with the server's code.
      const one = { ...kept.replicas[1], fleetAddressProblem: "What the agent said", fleetAddressReason: reason };
      const path = {
        ...kept,
        routes: [...kept.routes, { path: "/api", service: "shop-api", environment: "production", project: "default" }],
        replicas: [kept.replicas[0], one, { ...one, service: "shop-api" }],
      } as typeof kept;
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path }) },
        system: { getVersion: version },
      });
      const replicas = await screen.findByRole("listitem", { name: "Replicas" });
      const lines = within(replicas)
        .getAllByText((_, el) => el?.classList.contains("traffic-problem") ?? false)
        .map((el) => el.textContent);
      expect(lines).toEqual([words]);
      expect(within(replicas).getAllByRole("link", { name })).toHaveLength(1);
      expect(within(replicas).getByRole("link", { name })).toHaveAttribute("href", href);
      expect(within(replicas).queryByText("What the agent said")).not.toBeInTheDocument();
      expect(within(replicas).getByText("3 of 3 taking traffic · 2 need attention")).toBeInTheDocument();
    });

    // A replica on no Docker bridge says what it's on and what that costs, and opens where its
    // networks are set: its environment's Compose file for an admin, its app for anyone else
    // (#1060, and its review's M3).
    describe("on no Docker bridge", () => {
      const compose = "/servers/srv_2/docker/composes/env_01SHOP?view=file";
      const renderOn = (replicaNetworks: { name: string; driver: string }[], auth = authState()) => {
        const replica = {
          ...kept.replicas[1],
          fleetAddressProblem: "the fleet replica has no suitable Docker bridge",
          fleetAddressReason: FleetAddressReason.NO_BRIDGE,
          replicaNetworks,
          environmentId: "env_01SHOP",
        };
        const path = { ...kept, replicas: [kept.replicas[0], replica] } as typeof kept;
        renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
          domains: { getTrafficPath: () => ({ path }) },
          auth: { getAuthState: () => auth },
          system: { getVersion: version },
        });
      };
      const rowOf = async (label = "Replicas") => {
        const replicas = await screen.findByRole("listitem", { name: label });
        return within(replicas).getByRole("link", { name: "web-2" }).closest("li") as HTMLElement;
      };

      it("names the networks it's on, with its Compose file", async () => {
        renderOn([
          { name: "lan", driver: "macvlan" },
          { name: "swarm", driver: "overlay" },
        ]);
        const row = await rowOf();
        expect(
          within(row).getByText(
            "It's on no Docker bridge, only lan (macvlan) and swarm (overlay), so it's reached by its Docker address",
          ),
        ).toBeInTheDocument();
        expect(within(row).getByRole("link", { name: "Open Compose file" })).toHaveAttribute("href", compose);
        expect(within(row).queryByText(/no suitable Docker bridge/)).not.toBeInTheDocument();
      });

      it("opens its app for someone who can't open the server's stacks", async () => {
        renderOn([], authState({ user: { ...mira, role: Role.DEVELOPER } }));
        const row = await rowOf();
        expect(
          within(row).getByText("It's on no Docker bridge, so it's reached by its Docker address"),
        ).toBeInTheDocument();
        expect(await within(row).findByRole("link", { name: "Open app" })).toHaveAttribute("href", "/apps/svc_1");
        expect(within(row).queryByRole("link", { name: "Open Compose file" })).not.toBeInTheDocument();
      });

      it("says it in zh-CN", async () => {
        await activateLocale("zh-CN");
        try {
          renderOn([{ name: "lan", driver: "macvlan" }]);
          const row = await rowOf("副本");
          expect(
            within(row).getByText("它不在任何 Docker 网桥上，只在 lan (macvlan) 上，因此通过 Docker 地址访问它"),
          ).toBeInTheDocument();
          expect(within(row).getByRole("link", { name: "打开 Compose 文件" })).toHaveAttribute("href", compose);
        } finally {
          await activateLocale("en");
        }
      });
    });

    it.each(cases)("code $reason: $words", async ({ reason, problem, words, action }) => {
      render(reason, problem);
      const replicas = await screen.findByRole("listitem", { name: "Replicas" });
      const row = within(replicas).getByRole("link", { name: "web-2" }).closest("li") as HTMLElement;
      expect(within(row).getByText(words)).toBeInTheDocument();
      if (words !== "What the agent said")
        expect(within(row).queryByText("What the agent said")).not.toBeInTheDocument();
      const links = within(row)
        .getAllByRole("link")
        .filter((link) => link.textContent !== "web-2");
      if (action) {
        const [name, href] = action;
        expect(links.map((link) => link.textContent)).toEqual([name]);
        expect(within(row).getByRole("link", { name })).toHaveAttribute("href", href);
      } else {
        expect(links).toHaveLength(0);
      }
    });
  });

  // A fleet range conflict names the range and what conflicts in fields of their own, so the panel
  // says it in every language, once for its server, with what fixes it (#1041).
  describe("names what a fleet range conflicts with", () => {
    const docs =
      "https://github.com/Dockwell/dockwell/blob/main/docs/fleet.md#move-what-conflicts-with-the-fleet-range";
    const network = "4f1c9a8b7e6d5c4b3a2918f7e6d5c4b3a2918f7e6d5c4b3a2918f7e6d5c4b3a";
    const said =
      "fleet range 10.233.255.192/26 conflicts with Docker network shop. Use a fleet range outside that policy";
    const render = (rangeConflict: object | undefined, auth = authState()) => {
      const one = {
        ...kept.replicas[1],
        fleetAddressProblem: said,
        fleetAddressReason: FleetAddressReason.RANGE_CONFLICT,
        rangeConflict: rangeConflict && { range: "10.233.255.192/26", ...rangeConflict },
      };
      // Two apps' replicas on web-2, each with its server's conflict.
      const path = {
        ...kept,
        routes: [...kept.routes, { path: "/api", service: "shop-api", environment: "production", project: "default" }],
        replicas: [kept.replicas[0], one, { ...one, service: "shop-api" }],
      } as typeof kept;
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path }) },
        auth: { getAuthState: () => auth },
        system: { getVersion: version },
      });
    };
    const problems = (replicas: HTMLElement) =>
      within(replicas)
        .getAllByText((_, el) => el?.classList.contains("traffic-problem") ?? false)
        .map((el) => el.textContent);

    const then = ", so its replicas are reached by their Docker addresses";
    it.each([
      {
        kind: FleetRangeConflictKind.DOCKER_NETWORK,
        name: "shop",
        table: 0,
        words: `web-2's fleet range 10.233.255.192/26 conflicts with Docker network shop${then}`,
        links: [["Open network", `/servers/srv_2/docker/networks/${network}`]],
      },
      {
        kind: FleetRangeConflictKind.ROUTE,
        name: "10.233.255.0/24",
        table: 254,
        words: `web-2's fleet range 10.233.255.192/26 conflicts with the route to 10.233.255.0/24${then}`,
        command: "sudo ip route del 10.233.255.0/24 table 254",
        links: [["How to clear the conflict", docs]],
      },
      {
        kind: FleetRangeConflictKind.RULE,
        name: "100",
        table: 100,
        words: `web-2's fleet range 10.233.255.192/26 conflicts with the policy rule at priority 100${then}`,
        command: "sudo ip rule del priority 100",
        links: [["How to clear the conflict", docs]],
      },
      {
        kind: FleetRangeConflictKind.FLEET_TABLE_ROUTE,
        name: "",
        table: 24629,
        words: `web-2's fleet range 10.233.255.192/26 conflicts with a route Dockwell didn't add to its fleet routing table${then}`,
        command: "sudo ip route del default table 24629",
        links: [["How to clear the conflict", docs]],
      },
      {
        // A kind this panel doesn't know yet, as from a newer control plane.
        kind: 99 as FleetRangeConflictKind,
        name: "something",
        table: 0,
        words: `web-2's fleet range 10.233.255.192/26 conflicts with a route, a policy rule or a Docker network${then}`,
        links: [["How to clear the conflict", docs]],
      },
    ])("kind $kind, once for its server, with its fix", async ({ kind, name, table, words, command, links }) => {
      const writeText = vi.fn(async () => {});
      Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
      render({ kind, name, table, networkId: network });
      const replicas = await screen.findByRole("listitem", { name: "Replicas" });
      expect(problems(replicas)).toEqual([words]);
      const shown = within(replicas)
        .getAllByRole("link")
        .filter((link) => !/^(web|cache)-\d$/.test(link.textContent ?? ""))
        .map((link) => [link.textContent, link.getAttribute("href")]);
      expect(shown.filter(([label]) => label !== "Upgrade agent")).toEqual(links);
      const copy = within(replicas).queryAllByRole("button", { name: "Copy the command" });
      if (command) {
        expect(copy).toHaveLength(1);
        await userEvent.click(copy[0] as HTMLElement);
        expect(writeText).toHaveBeenCalledWith(command);
      } else {
        expect(copy).toHaveLength(0);
      }
      expect(within(replicas).queryByText(/Use a fleet range outside/)).not.toBeInTheDocument();
      expect(within(replicas).getByText("3 of 3 taking traffic · 2 need attention")).toBeInTheDocument();
    });

    it.each([
      { kind: FleetRangeConflictKind.DOCKER_NETWORK, name: "shop" },
      { kind: FleetRangeConflictKind.ROUTE, name: "10.233.255.0/24", table: 254 },
      { kind: FleetRangeConflictKind.RULE, name: "100", table: 100 },
    ])("gives someone who can't change the server, for kind $kind, the docs an admin follows", async (conflict) => {
      render({ ...conflict, networkId: network }, authState({ user: { ...mira, role: Role.DEVELOPER } }));
      const replicas = await screen.findByRole("listitem", { name: "Replicas" });
      expect(await within(replicas).findByRole("link", { name: "How an admin clears it" })).toHaveAttribute(
        "href",
        docs,
      );
      expect(problems(replicas)[0]).toMatch(/^web-2's fleet range 10\.233\.255\.192\/26 conflicts with /);
      expect(within(replicas).queryByRole("link", { name: "Open network" })).not.toBeInTheDocument();
      expect(within(replicas).queryByRole("button", { name: "Copy the command" })).not.toBeInTheDocument();
    });

    it("keeps the words it came with on each replica, with the docs, when it names nothing", async () => {
      render(undefined);
      const replicas = await screen.findByRole("listitem", { name: "Replicas" });
      expect(problems(replicas)).toEqual([
        "Fleet range 10.233.255.192/26 conflicts with Docker network shop. Use a fleet range outside that policy",
        "Fleet range 10.233.255.192/26 conflicts with Docker network shop. Use a fleet range outside that policy",
      ]);
      expect(within(replicas).getAllByRole("link", { name: "How to clear the conflict" })[0]).toHaveAttribute(
        "href",
        docs,
      );
    });

    it("says it in zh-CN", async () => {
      await activateLocale("zh-CN");
      try {
        render({ kind: FleetRangeConflictKind.DOCKER_NETWORK, name: "shop", networkId: network });
        const replicas = await screen.findByRole("listitem", { name: "副本" });
        expect(problems(replicas)).toEqual([
          "web-2 的集群地址段 10.233.255.192/26 与 Docker 网络 shop 冲突，因此通过 Docker 地址访问它的副本",
        ]);
        expect(within(replicas).getByRole("link", { name: "打开网络" })).toHaveAttribute(
          "href",
          `/servers/srv_2/docker/networks/${network}`,
        );
      } finally {
        await activateLocale("en");
      }
    });

    // A bridge the private network leased in the range before it was reserved is Dockwell's own,
    // so the conflict offers the reviewed plan that moves it, not a page that can't (#1060).
    describe("held by a bridge the private network leased", () => {
      const bridge = "dockwell-mesh-env_01jshop";
      const leased = { kind: FleetRangeConflictKind.DOCKER_NETWORK, name: bridge, networkId: network, leased: true };
      const move = {
        engineId: network,
        name: bridge,
        subnet: "10.233.255.192/26",
        containers: [
          { containerId: "c".repeat(64), name: "env_01jshop-shop-1", restarts: true },
          { containerId: "d".repeat(64), name: "env_01jshop-jobs-1" },
        ],
      };
      const planned = () =>
        create(ChangeSchema, {
          id: "chg_move",
          summary: `Move network ${bridge} out of the fleet range on web-2`,
          state: ChangeState.PLANNED,
          plan: {
            fingerprint: "f1e2d3c4b5a69788",
            resources: [
              {
                id: "res_host",
                resource: { kind: "host", scope: "srv_2", name: "host" },
                action: PlanAction.UPDATE,
                dockerMaintenance: { networkMove: move },
                servers: ["srv_2"],
              },
            ],
            servers: [
              {
                serverId: "srv_2",
                serverName: "web-2",
                steps: [
                  {
                    resourceId: "res_host",
                    resource: { kind: "host", scope: "srv_2", name: "host" },
                    action: PlanAction.UPDATE,
                    dockerMaintenance: { networkMove: move },
                  },
                ],
              },
            ],
          },
        });
      const renderLeased = (auth = authState()) => {
        const plan = vi.fn((_request: PlanDockerMaintenanceRequest) => ({ change: planned() }));
        const one = {
          ...kept.replicas[1],
          fleetAddressProblem: said,
          fleetAddressReason: FleetAddressReason.RANGE_CONFLICT,
          rangeConflict: { range: "10.233.255.192/26", ...leased },
        };
        const path = { ...kept, replicas: [kept.replicas[0], one] } as typeof kept;
        renderWithApi(
          <ChangeSheetProvider>
            <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
          </ChangeSheetProvider>,
          {
            domains: { getTrafficPath: () => ({ path }) },
            docker: { planDockerMaintenance: plan },
            changes: { discardChange: () => ({}) },
            auth: { getAuthState: () => auth },
            system: { getVersion: version },
          },
        );
        return plan;
      };

      it("says so, and its Move network opens the plan that moves it", async () => {
        const plan = renderLeased();
        const replicas = await screen.findByRole("listitem", { name: "Replicas" });
        expect(problems(replicas)).toEqual([
          `web-2's fleet range 10.233.255.192/26 is held by private network bridge ${bridge}${then}`,
        ]);
        // In code, where an x between digits stays an x (#1060's review, L2).
        expect(within(replicas).getByText(bridge, { selector: "code" })).toBeVisible();
        expect(within(replicas).queryByRole("link", { name: "Open network" })).not.toBeInTheDocument();
        await userEvent.click(within(replicas).getByRole("button", { name: "Move network" }));
        await waitFor(() => expect(plan).toHaveBeenCalledOnce());
        expect(plan.mock.calls[0]?.[0].operation).toMatchObject({
          case: "networkMove",
          value: { network: { serverId: "srv_2", engineId: network, kind: DockerObjectKind.NETWORK } },
        });
        const sheet = await screen.findByRole("dialog", { name: "Review plan" });
        expect(sheet).toHaveTextContent(`Move network ${bridge} on web-2 out of the fleet range`);
        expect(sheet).toHaveTextContent(
          "From 10.233.255.192/26 to a free subnet. Connections over it drop while its containers come off and go back on, and the running ones restart with new addresses",
        );
        // What the interruption is, never "no downtime" (#1060's review, H2).
        expect(sheet).toHaveTextContent("connections over it drop, and 1 container restarts");
        expect(sheet).not.toHaveTextContent(/no downtime/i);
        const shop = within(sheet).getByText("env_01jshop-shop-1").closest("div") as HTMLElement;
        expect(within(shop).getByText("Restarts")).toBeVisible();
        const jobs = within(sheet).getByText("env_01jshop-jobs-1").closest("div") as HTMLElement;
        expect(within(jobs).queryByText("Restarts")).not.toBeInTheDocument();
        expect(within(sheet).getByText("env_01jshop-shop-1")).toBeVisible();
        expect(sheet).toHaveTextContent("No undo");
      });

      it("gives someone who can't change the server the docs an admin follows", async () => {
        renderLeased(authState({ user: { ...mira, role: Role.DEVELOPER } }));
        const replicas = await screen.findByRole("listitem", { name: "Replicas" });
        expect(await within(replicas).findByRole("link", { name: "How an admin clears it" })).toHaveAttribute(
          "href",
          docs,
        );
        expect(within(replicas).queryByRole("button", { name: "Move network" })).not.toBeInTheDocument();
      });

      it("says it in zh-CN", async () => {
        await activateLocale("zh-CN");
        try {
          renderLeased();
          const replicas = await screen.findByRole("listitem", { name: "副本" });
          expect(problems(replicas)).toEqual([
            `web-2 的集群地址段 10.233.255.192/26 被私有网络网桥 ${bridge} 占用，因此通过 Docker 地址访问它的副本`,
          ]);
          expect(within(replicas).getByRole("button", { name: "移动网络" })).toBeVisible();
        } finally {
          await activateLocale("en");
        }
      });
    });

    it("gives the command and the docs in zh-CN for a policy rule", async () => {
      await activateLocale("zh-CN");
      try {
        render({ kind: FleetRangeConflictKind.RULE, name: "100", table: 100 });
        const replicas = await screen.findByRole("listitem", { name: "副本" });
        expect(problems(replicas)).toEqual([
          "web-2 的集群地址段 10.233.255.192/26 与优先级为 100 的策略路由规则冲突，因此通过 Docker 地址访问它的副本",
        ]);
        expect(within(replicas).getByRole("button", { name: "复制命令" })).toBeVisible();
        expect(within(replicas).getByRole("link", { name: "如何解决冲突" })).toHaveAttribute("href", docs);
      } finally {
        await activateLocale("en");
      }
    });
  });

  // The command that removes what conflicts, for each kind the panel can name (#1041's review, M3).
  it.each([
    [
      { kind: FleetRangeConflictKind.ROUTE, name: "10.233.255.0/24", table: 100 },
      "sudo ip route del 10.233.255.0/24 table 100",
    ],
    [
      { kind: FleetRangeConflictKind.ROUTE, name: "10.233.255.0/24", table: 0 },
      "sudo ip route del 10.233.255.0/24 table 254",
    ],
    [
      { kind: FleetRangeConflictKind.FLEET_TABLE_ROUTE, name: "10.233.255.200/32", table: 24629 },
      "sudo ip route del 10.233.255.200/32 table 24629",
    ],
    [{ kind: FleetRangeConflictKind.FLEET_TABLE_ROUTE, name: "", table: 0 }, "sudo ip route del default table 24629"],
    [{ kind: FleetRangeConflictKind.RULE, name: "32000", table: 52 }, "sudo ip rule del priority 32000"],
    [{ kind: FleetRangeConflictKind.DOCKER_NETWORK, name: "shop", table: 0 }, undefined],
    [{ kind: FleetRangeConflictKind.RULE, name: "", table: 0 }, undefined],
    [
      { kind: FleetRangeConflictKind.ROUTE, name: "2001:db8::/48", table: 254 },
      "sudo ip route del 2001:db8::/48 table 254",
    ],
    // Anything but a prefix or a number never becomes a command a person runs as root.
    [{ kind: FleetRangeConflictKind.ROUTE, name: "10.0.0.0/8; rm -rf /", table: 254 }, undefined],
    [{ kind: FleetRangeConflictKind.ROUTE, name: "$(id)", table: 254 }, undefined],
    [{ kind: FleetRangeConflictKind.ROUTE, name: "300.1.1.1/24", table: 254 }, undefined],
    [{ kind: FleetRangeConflictKind.FLEET_TABLE_ROUTE, name: "default && id", table: 24629 }, undefined],
    [{ kind: FleetRangeConflictKind.RULE, name: "100 || id", table: 0 }, undefined],
  ])("removes %o with %s", (conflict, command) => {
    expect(removeCommand({ range: "10.233.255.192/26", networkId: "", ...conflict } as FleetRangeConflict)).toBe(
      command,
    );
  });

  it("holds out a replica whose database link fails, with why and its fix (ADR 0134)", async () => {
    const first = kept.replicas[0] as (typeof kept.replicas)[number];
    const path = {
      ...kept,
      replicas: [
        first,
        {
          service: "shop",
          serverId: "srv_2",
          serverName: "web-2",
          health: HealthState.HEALTHY,
          share: 0.5,
          reachable: true,
          linkHold: {
            link: "db",
            database: "shared-db",
            databaseId: "svc_shared",
            databaseServerId: "srv_3",
            databaseServer: "web-3",
            problem: LinkReachProblem.TIMED_OUT,
            passedOver: true,
          },
        },
      ],
    };
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path }) },
    });
    const replicas = await screen.findByRole("listitem", { name: "Replicas" });
    expect(await within(replicas).findByText("Held out · can't reach shared-db")).toBeInTheDocument();
    expect(within(replicas).getByText("shared-db didn't answer within 5 s")).toBeInTheDocument();
    expect(within(replicas).getByRole("link", { name: "Open private network" })).toHaveAttribute("href", "/servers");
    // Its stale share isn't shown as requests it takes.
    expect(within(replicas).getAllByText("50% of requests")).toHaveLength(1);
  });

  it("says AAAA records follow the IPv4 check where the control server has no IPv6", async () => {
    const noV6 = {
      ...kept,
      entry: {
        ...kept.entry,
        ipv6Unchecked: true,
        records: [
          ...kept.entry.records,
          { type: "AAAA", address: "2001:db8::1", serverId: "srv_1", serverName: "web-1" },
        ],
      },
    };
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path: noV6 }) },
    });
    const dns = await screen.findByRole("listitem", { name: "DNS" });
    expect(
      within(dns).getByText("AAAA records follow the IPv4 check, as the control server has no IPv6"),
    ).toBeInTheDocument();
  });

  it("gives the addresses to point it at where Dockwell doesn't keep its records", async () => {
    const byHand = {
      ...kept,
      mesh: false,
      entry: { pointAt: ["192.0.2.1", "192.0.2.2"], records: [] },
    };
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path: byHand }) },
    });
    const dns = await screen.findByRole("listitem", { name: "DNS" });
    expect(within(dns).getByText("Point app.example.com at")).toBeInTheDocument();
    expect(within(dns).getByText("192.0.2.2")).toBeInTheDocument();
    expect(within(dns).getByRole("button", { name: "Copy addresses" })).toBeInTheDocument();
    expect(within(dns).getByRole("link", { name: "Connect the zone" })).toHaveAttribute(
      "href",
      "/settings/integrations",
    );
    expect(screen.getByText("Each server sends to its own replicas")).toBeInTheDocument();
  });

  it("keeps the servers its plan left out in sight, each with why it waits and its way on (#1049's review, M4; F12)", async () => {
    const waits = {
      ...kept,
      awaiting: [
        { serverId: "srv_3", serverName: "web-3", reason: TrafficAwaitedReason.DOWN },
        { serverId: "srv_6", serverName: "web-6", reason: TrafficAwaitedReason.WAITING_AGENT },
        { serverId: "srv_4", serverName: "web-4", reason: TrafficAwaitedReason.OLD_AGENT },
        { serverId: "srv_5", serverName: "web-5", reason: TrafficAwaitedReason.MESH_OFF },
      ],
    };
    const { unmount } = renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path: waits }) },
    });
    const ingress = await screen.findByRole("listitem", { name: "Ingress" });
    expect(within(ingress).getByText("Down · added when it's back")).toBeVisible();
    expect(within(ingress).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    expect(within(ingress).getByText("Waiting for its agent · added when it connects")).toBeVisible();
    expect(within(ingress).getByRole("button", { name: "Copy the start command" })).toBeVisible();
    expect(within(ingress).getByText("Back · its agent is too old to serve app.example.com")).toBeVisible();
    expect(within(ingress).getByText("Back · its private network is off")).toBeVisible();
    expect(within(ingress).getByRole("button", { name: "Set up private network" })).toBeVisible();
    unmount();

    // F12: zh-CN awaited away wording reuses shared useServerState words (宕机 / 等待代理连接).
    await activateLocale("zh-CN");
    try {
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path: waits }) },
      });
      const zhIngress = await screen.findByRole("listitem", { name: "入口" });
      expect(within(zhIngress).getByText("宕机 · 恢复后自动加入")).toBeVisible();
      expect(within(zhIngress).getByText("等待代理连接 · 连接后自动加入")).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });

  it("links a website route to the website rather than its internal web service (M1)", async () => {
    const sitePath = {
      ...kept,
      domain: "blog.example.com",
      routes: [
        { path: "", service: "web", serviceId: "svc_blogweb", environment: "production", project: "blog-example-com" },
        { path: "/api", service: "api", serviceId: "svc_api", environment: "production", project: "default" },
      ],
      replicas: [
        { ...kept.replicas[0], service: "web" },
        { ...kept.replicas[1], service: "api" },
      ],
    };
    renderWithApi(<TrafficPathSheet domain="blog.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path: sitePath }) },
      websites: {
        listWebsites: () => ({
          websites: [
            {
              id: "prj_blog",
              name: "blog-example-com",
              domain: "blog.example.com",
              environmentId: "env_blog",
              serviceId: "svc_blogweb",
            },
          ],
        }),
      },
      services: {
        listServices: () => ({
          services: [
            { id: "svc_blogweb", resource: { kind: "service", scope: "env_blog", name: "web" } },
            { id: "svc_api", resource: { kind: "service", scope: "env_1", name: "api" } },
          ],
        }),
      },
    });
    const route = await screen.findByRole("listitem", { name: "Route" });
    // The site's own domain is already on the line, so the link says "Website" alone (N2).
    expect(within(route).getByRole("link", { name: "Website" })).toHaveAttribute("href", "/websites/prj_blog");
    expect(within(route).queryByRole("link", { name: "web" })).not.toBeInTheDocument();
    expect(route).not.toHaveTextContent(/in blog-example-com/);
    expect(route).not.toHaveTextContent(/Website · /);
    const replicas = screen.getByRole("listitem", { name: "Replicas" });
    expect(within(replicas).getByRole("region", { name: "Website" })).toBeInTheDocument();
    expect(within(replicas).getByRole("heading", { name: "Website" })).toBeInTheDocument();
  });

  it("names Hetzner when a fleet domain's direct DNS records live in Hetzner DNS", async () => {
    const hzPath = create(TrafficPathSchema, {
      domain: "fleet.example.com",
      mesh: true,
      entry: {
        provider: "hetzner",
        providerKind: "hetzner",
        zone: "example.com",
        ttl: 60,
        records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "hz-1" }],
      },
      ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true, share: 1 }],
      routes: [{ path: "/", service: "web" }],
      replicas: [
        {
          service: "web",
          serverId: "srv_1",
          serverName: "hz-1",
          health: HealthState.HEALTHY,
          reachable: true,
          share: 1,
        },
      ],
    });
    renderWithApi(<TrafficPathSheet domain="fleet.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path: hzPath }) },
    });
    const dns = await screen.findByRole("listitem", { name: "DNS" });
    expect(within(dns).getByText("Hetzner, zone example.com")).toBeVisible();
    expect(within(dns).getByText("A 203.0.113.10")).toBeVisible();
  });

  describe("live DNS provider move (ADR 0138)", () => {
    it("offers Move to Hetzner DNS when another eligible provider covers the domain", async () => {
      const user = userEvent.setup();
      const planMove = vi.fn(() => ({
        change: create(ChangeSchema, {
          id: "chg_move_start",
          summary: "Start moving app.example.com DNS from cloudflare to hetzner",
          state: ChangeState.PLANNED,
          plan: { fingerprint: "fp_1" },
        }),
      }));
      const pathWithEnv = {
        ...kept,
        environmentId: "env_prod",
        entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare" },
      };
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: {
            getTrafficPath: () => ({ path: pathWithEnv }),
            listDnsProviders: () => ({
              providers: [
                {
                  id: "dnp_cf",
                  name: "cloudflare",
                  provider: "cloudflare",
                  zones: ["example.com"],
                  everyProject: true,
                },
                { id: "dnp_hz", name: "hetzner", provider: "hetzner", zones: ["example.com"], everyProject: true },
              ],
            }),
            planDnsProviderMove: planMove,
          },
          resources: {
            listResources: (req) => ({
              resources:
                req.kind === "environment"
                  ? [{ id: "env_prod", resource: { kind: "environment", scope: "prj_1", name: "production" } }]
                  : [{ id: "prj_1", resource: { kind: "project", name: "default" } }],
            }),
          },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      const moveBtn = await within(dns).findByRole("button", { name: "Move to Hetzner DNS" });
      await user.click(moveBtn);
      await waitFor(() => {
        expect(planMove).toHaveBeenCalledWith(
          expect.objectContaining({
            domain: "app.example.com",
            action: DnsProviderMoveAction.START,
            dnsProvider: "hetzner",
          }),
          expect.anything(),
        );
      });
    });

    it("shows each provider's rows separately with phase badge, nameservers, check again, cancel and finish actions", async () => {
      const user = userEvent.setup();
      const getTrafficPath = vi.fn((req: { domain?: string; checkDnsMove?: boolean }) => ({
        path: create(TrafficPathSchema, {
          ...kept,
          environmentId: "env_prod",
          entry: {
            provider: "cloudflare",
            providerKind: "cloudflare",
            zone: "example.com",
            ttl: 60,
            records: [
              { type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "web-1", externallyEdited: true },
            ],
          },
          dnsMove: {
            phase: req.checkDnsMove ? DnsMovePhase.VERIFIED : DnsMovePhase.DUAL_PUBLISHED,
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            fromZone: "example.com",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            toZone: "example.com",
            expectedNameservers: ["helium.ns.hetzner.de", "hydrogen.ns.hetzner.com"],
            canCancel: !req.checkDnsMove,
            canFinish: Boolean(req.checkDnsMove),
            fromUnreadable: false,
            destinationEntry: {
              provider: "hetzner",
              providerKind: "hetzner",
              zone: "example.com",
              ttl: 60,
              records: [{ type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "web-1" }],
            },
          },
        }),
      }));
      const planMove = vi.fn(() => ({
        change: create(ChangeSchema, {
          id: "chg_move_action",
          summary: "Cancel move",
          state: ChangeState.PLANNED,
          plan: { fingerprint: "fp_cancel" },
        }),
      }));

      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: { getTrafficPath, planDnsProviderMove: planMove },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns).getByText("Moving to Hetzner · waiting for delegation")).toBeVisible();
      expect(within(dns).getByText("Changed outside Dockwell")).toBeVisible();
      expect(within(dns).getByText("Current · Cloudflare, zone example.com")).toBeVisible();
      expect(within(dns).getByText("New · Hetzner, zone example.com")).toBeVisible();
      expect(within(dns).getByText("helium.ns.hetzner.de")).toBeVisible();
      expect(within(dns).getByRole("button", { name: "Copy nameservers" })).toBeVisible();
      expect(within(dns).getAllByText("A 192.0.2.1")).toHaveLength(2);
      expect(within(dns).queryByRole("button", { name: "Finish move" })).not.toBeInTheDocument();

      // Clicking Check again sends checkDnsMove=true.
      await user.click(within(dns).getByRole("button", { name: "Check again" }));
      await waitFor(() => {
        expect(getTrafficPath).toHaveBeenCalledWith(
          expect.objectContaining({ domain: "app.example.com", checkDnsMove: true }),
          expect.anything(),
        );
      });

      // Clicking Cancel move inside the More menu calls PlanDnsProviderMove with CANCEL.
      await user.click(within(dns).getByRole("button", { name: "More actions for app.example.com move" }));
      await user.click(await screen.findByRole("menuitem", { name: "Cancel move" }));
      await waitFor(() => {
        expect(planMove).toHaveBeenCalledWith(
          expect.objectContaining({ domain: "app.example.com", action: DnsProviderMoveAction.CANCEL }),
          expect.anything(),
        );
      });
    });

    // ADR 0138, section 8: a provider visitors may reach that doesn't answer for a serving
    // server says so under its own records.
    it("says under each provider which nameserver doesn't answer", async () => {
      const path = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          records: [{ type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "web-1" }],
        },
        dnsMove: {
          phase: DnsMovePhase.DELEGATED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          gaps: [
            {
              side: TrafficDnsMoveGap_Side.SOURCE,
              provider: "cloudflare",
              code: DnsMoveDetailCode.AUTH_UNREACHABLE,
              nameserver: "ada.ns.cloudflare.com",
              recordType: "A",
            },
            {
              side: TrafficDnsMoveGap_Side.OTHER,
              code: DnsMoveDetailCode.AUTH_DNS_ERROR,
              nameserver: "ns1.elsewhere.example.net",
              recordType: "A",
              full: true,
            },
            {
              side: TrafficDnsMoveGap_Side.DESTINATION,
              provider: "hetzner",
              code: DnsMoveDetailCode.AUTH_MISSING_ADDRESS,
              nameserver: "oxygen.ns.hetzner.com",
              recordType: "A",
              address: "192.0.2.1",
              serverId: "srv_1",
              serverName: "web-1",
            },
          ],
          destinationEntry: {
            provider: "hetzner",
            providerKind: "hetzner",
            zone: "example.com",
            records: [{ type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "web-1" }],
          },
        },
      });
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        domains: { getTrafficPath: () => ({ path }) },
      });
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      const current = within(dns).getByText("Current · Cloudflare, zone example.com").closest("section");
      const fresh = within(dns).getByText("New · Hetzner, zone example.com").closest("section");
      if (!current || !fresh) throw new Error("the provider groups are missing");
      expect(within(current as HTMLElement).getByText("ada.ns.cloudflare.com doesn't answer")).toBeVisible();
      expect(within(dns).getByText("The nameservers the registrar names don't answer for this domain")).toBeVisible();
      expect(
        within(fresh as HTMLElement).getByText("oxygen.ns.hetzner.com doesn't answer with web-1's address 192.0.2.1"),
      ).toBeVisible();
    });

    it("localizes the structured refusal when Finish loses verification", async () => {
      await activateLocale("zh-CN");
      try {
        const path = create(TrafficPathSchema, {
          ...kept,
          environmentId: "env_prod",
          dnsMove: {
            phase: DnsMovePhase.VERIFIED,
            fromProviderKind: "cloudflare",
            toProviderKind: "hetzner",
            canFinish: true,
          },
        });
        renderWithApi(
          <ChangeSheetProvider>
            <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
          </ChangeSheetProvider>,
          {
            domains: {
              getTrafficPath: () => ({ path }),
              planDnsProviderMove: () => {
                throw new ConnectError("English server refusal", Code.FailedPrecondition, {
                  "dockwell-error": "dns_move_refused",
                  "dockwell-dns-move": JSON.stringify({
                    code: DnsMoveDetailCode.AUTH_MISSING_ADDRESS,
                    domain: "app.example.com",
                    nameserver: "oxygen.ns.hetzner.com",
                    recordType: "A",
                    address: "192.0.2.1",
                  }),
                });
              },
            },
          },
        );
        await userEvent.click(await screen.findByRole("button", { name: "完成迁移" }));
        expect(
          await screen.findByText("oxygen.ns.hetzner.com 尚未为 app.example.com 返回 A 记录 192.0.2.1。"),
        ).toBeVisible();
        expect(screen.queryByText("English server refusal")).not.toBeInTheDocument();
        expect(screen.getByRole("link", { name: "打开流量路径" })).toBeVisible();
      } finally {
        await activateLocale("en");
      }
    });

    it("offers Finish and release old records when verified and the old provider is unreadable", async () => {
      const user = userEvent.setup();
      const planMove = vi.fn(() => ({
        change: create(ChangeSchema, {
          id: "chg_move_release",
          summary: "Finish moving app.example.com DNS to Hetzner and release old records",
          state: ChangeState.PLANNED,
          plan: {
            fingerprint: "fp_rel",
            hostAccess: true,
            summary: { change: 1 },
            resources: [
              {
                id: "rte_app",
                resource: { kind: "route", scope: "env_prod", name: "app" },
                action: PlanAction.UPDATE,
                servers: ["srv_1"],
              },
            ],
            notes: [
              {
                reason: "dns_move_finish_release",
                message:
                  "Switches app.example.com to Hetzner and lets go of the old records at Cloudflare without contacting Cloudflare",
                names: ["app.example.com", "Cloudflare", "Hetzner"],
              },
            ],
          },
        }),
      }));
      const path = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "web-1" }],
        },
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canCancel: false,
          canFinish: true,
          fromUnreadable: true,
          destinationEntry: {
            provider: "hetzner",
            providerKind: "hetzner",
            zone: "example.com",
            ttl: 60,
            records: [{ type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "web-1" }],
          },
        },
      });
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: {
            getTrafficPath: () => ({ path }),
            planDnsProviderMove: planMove,
          },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns).getByText("Ready to switch to Hetzner")).toBeVisible();
      await user.click(within(dns).getByRole("button", { name: "More actions for app.example.com move" }));
      expect(screen.queryByRole("menuitem", { name: "Cancel move" })).not.toBeInTheDocument();
      await user.keyboard("{Escape}");
      const releaseBtn = within(dns).getByRole("button", { name: "Finish and release old records" });
      await user.click(releaseBtn);
      await waitFor(() => {
        expect(planMove).toHaveBeenCalledWith(
          expect.objectContaining({
            domain: "app.example.com",
            action: DnsProviderMoveAction.FINISH,
            releaseWithoutDelete: true,
          }),
          expect.anything(),
        );
      });
      // D18: Release plan opens ChangeSheet requiring admin passkey step-up.
      const dialog = await screen.findByRole("dialog", { name: "Review plan" });
      expect(dialog).toBeVisible();
    });

    it("gates nameservers in PLANNED and DNSSEC, shows quiet-wait end time, localizes port-53 detail, and hides Check again for non-admins (D1, D7, D8, D9, D12, D13)", async () => {
      const future = new Date(Date.now() + 28 * 3600 * 1000);
      const baseMove = {
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        fromZone: "example.com",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
        toZone: "example.com",
        expectedNameservers: ["helium.ns.hetzner.de", "hydrogen.ns.hetzner.com"],
        destinationEntry: {
          provider: "hetzner",
          providerKind: "hetzner",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "web-1" }],
        },
      };

      // 1. PLANNED hides Copy nameservers even when expectedNameservers is populated (D7).
      const planned = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare" },
        dnsMove: {
          ...baseMove,
          phase: DnsMovePhase.PLANNED,
          canCancel: true,
          detailCode: DnsMoveDetailCode.DESTINATION_RECORD_HELD,
          detailRecordType: "A",
          detailAddress: "192.0.2.2",
        },
      });
      const r1 = renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: { getTrafficPath: () => ({ path: planned }) },
          auth: { getAuthState: () => authState({ user: { ...mira, role: Role.VIEWER } }) },
        },
      );
      const dns1 = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns1).queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
      // D13: Non-admin viewer sees no Check again button.
      expect(within(dns1).queryByRole("button", { name: "Check again" })).not.toBeInTheDocument();
      expect(
        within(dns1).getByText("A record 192.0.2.2 at Hetzner is held until the server serves app.example.com."),
      ).toBeVisible();
      r1.unmount();

      // 2. DNSSEC active hides nameservers and Copy (D9).
      const dnssec = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare" },
        dnsMove: {
          ...baseMove,
          phase: DnsMovePhase.DUAL_PUBLISHED,
          dnssecActive: true,
          canCancel: true,
          detailCode: DnsMoveDetailCode.DNSSEC_ACTIVE,
        },
      });
      const r2 = renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        { domains: { getTrafficPath: () => ({ path: dnssec }) } },
      );
      const dns2 = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns2).getByText("Moving to Hetzner · DNSSEC still active")).toBeVisible();
      expect(within(dns2).queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
      r2.unmount();

      // 3. VERIFIED inside quiet period shows compact state with end time and hides Finish (D1).
      const quietWait = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare" },
        dnsMove: {
          ...baseMove,
          phase: DnsMovePhase.VERIFIED,
          canCancel: false,
          canFinish: false,
          finishReadyAt: timestampFromDate(future),
          detailCode: DnsMoveDetailCode.QUIET_WAIT,
        },
      });
      const r3 = renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        { domains: { getTrafficPath: () => ({ path: quietWait }) } },
      );
      const dns3 = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns3).getByText(/Ready to switch in 1 d 4 h ·/)).toBeVisible();
      expect(within(dns3).queryByRole("button", { name: "Finish move" })).not.toBeInTheDocument();
      r3.unmount();

      // 4. Unreadable delegation (port 53 blocked) translates honestly in zh-CN (D8, D12).
      await activateLocale("zh-CN");
      try {
        const noReply = create(TrafficPathSchema, {
          ...kept,
          environmentId: "env_prod",
          entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare" },
          dnsMove: {
            ...baseMove,
            phase: DnsMovePhase.DUAL_PUBLISHED,
            canCancel: false,
            detailCode: DnsMoveDetailCode.DELEGATION_NO_REPLY,
            cancelBlockedCode: DnsMoveDetailCode.DELEGATION_NO_REPLY,
          },
        });
        const r4 = renderWithApi(
          <ChangeSheetProvider>
            <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
          </ChangeSheetProvider>,
          { domains: { getTrafficPath: () => ({ path: noReply }) } },
        );
        const dns4 = await screen.findByRole("listitem", { name: "DNS" });
        expect(within(dns4).getByText("正在迁移至 Hetzner · 无法读取委派")).toBeVisible();
        expect(within(dns4).getByText(/53 端口/)).toBeVisible();
        expect(within(dns4).queryByRole("button", { name: "复制域名服务器" })).not.toBeInTheDocument();
        r4.unmount();
      } finally {
        await activateLocale("en");
      }

      // 5. N8: Copy nameservers shows for delegation states fixed by setting the
      // registrar's nameservers (MIXED, PARENT_DELEGATION_MISMATCH, NO_NS, NXDOMAIN)
      // and hides when this server can't confirm DNSSEC.
      for (const tc of [
        { code: DnsMoveDetailCode.DELEGATION_MIXED, show: true },
        { code: DnsMoveDetailCode.PARENT_DELEGATION_MISMATCH, show: true },
        { code: DnsMoveDetailCode.DELEGATION_NO_NS, show: true },
        { code: DnsMoveDetailCode.DELEGATION_NXDOMAIN, show: true },
        { code: DnsMoveDetailCode.DNSSEC_UNCHECKED, show: false },
      ]) {
        const path = create(TrafficPathSchema, {
          ...kept,
          environmentId: "env_prod",
          entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare" },
          dnsMove: {
            ...baseMove,
            phase: DnsMovePhase.DUAL_PUBLISHED,
            canCancel: false,
            detailCode: tc.code,
          },
        });
        const r = renderWithApi(
          <ChangeSheetProvider>
            <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
          </ChangeSheetProvider>,
          { domains: { getTrafficPath: () => ({ path }) } },
        );
        const dns = await screen.findByRole("listitem", { name: "DNS" });
        if (tc.show) {
          expect(within(dns).getByRole("button", { name: "Copy nameservers" })).toBeVisible();
        } else {
          expect(within(dns).queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
        }
        r.unmount();
      }
    });

    it.each([
      {
        phase: DnsMovePhase.FINISHING,
        badge: "Finishing move to Hetzner",
        heading: "Previous · Cloudflare, zone example.com",
        action: "Finish move",
      },
      {
        phase: DnsMovePhase.CANCELLING,
        badge: "Cancelling move to Hetzner",
        heading: "Cleaning up · Hetzner, zone example.com",
        action: "Cancel move",
      },
      {
        phase: DnsMovePhase.FINISHING,
        badge: "Finishing move to Hetzner",
        heading: "Previous · Cloudflare, zone example.com",
        unreadable: true,
      },
    ])("shows $badge with its remaining records and actions", async ({ phase, badge, heading, action, unreadable }) => {
      const path = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        dnsMove: {
          phase,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canFinish: action === "Finish move",
          canCancel: action === "Cancel move",
          detailCode: unreadable ? DnsMoveDetailCode.DELEGATION_NO_REPLY : DnsMoveDetailCode.UNSPECIFIED,
        },
      });
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        { domains: { getTrafficPath: () => ({ path }) } },
      );
      const user = userEvent.setup();
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns).getByText(badge)).toBeVisible();
      expect(within(dns).getByText(heading)).toBeVisible();
      const finishBtn = within(dns).queryByRole("button", { name: "Finish move" });
      if (action === "Finish move") expect(finishBtn).toBeVisible();
      else expect(finishBtn).not.toBeInTheDocument();
      await user.click(within(dns).getByRole("button", { name: "More actions for app.example.com move" }));
      const cancelItem = screen.queryByRole("menuitem", { name: "Cancel move" });
      if (action === "Cancel move") expect(cancelItem).toBeVisible();
      else expect(cancelItem).not.toBeInTheDocument();
      await user.keyboard("{Escape}");
      if (unreadable) {
        expect(within(dns).getByText(/got no answer from public DNS resolvers on port 53/)).toBeVisible();
        expect(within(dns).getByRole("button", { name: "Check again" })).toBeVisible();
      }
    });

    it.each([
      [DnsMovePhase.PLANNED, Role.ADMIN],
      [DnsMovePhase.DUAL_PUBLISHED, Role.ADMIN],
      [DnsMovePhase.DELEGATED, Role.ADMIN],
      [DnsMovePhase.VERIFIED, Role.ADMIN],
      [DnsMovePhase.FINISHING, Role.ADMIN],
      [DnsMovePhase.CANCELLING, Role.ADMIN],
      [DnsMovePhase.RELEASING, Role.ADMIN],
      [DnsMovePhase.CANCELLING, Role.VIEWER],
    ])("offers a reviewed release during a DNS outage in phase %s to role %s", async (phase, role) => {
      const user = userEvent.setup();
      const planMove = vi.fn(() => ({
        change: create(ChangeSchema, {
          id: "chg_release",
          summary: "Release DNS management for app.example.com",
          state: ChangeState.PLANNED,
          plan: {
            fingerprint: "fp_release",
            hostAccess: true,
            summary: { change: 1 },
            resources: [
              {
                id: "rte_app",
                resource: { kind: "route", scope: "env_prod", name: "app" },
                action: PlanAction.UPDATE,
                servers: ["srv_1"],
              },
            ],
          },
        }),
      }));
      const path = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        dnsMove: {
          phase,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          detailCode: DnsMoveDetailCode.DELEGATION_NO_REPLY,
        },
      });
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          auth: { getAuthState: () => authState({ user: { ...mira, role } }) },
          domains: { getTrafficPath: () => ({ path }), planDnsProviderMove: planMove },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      const more = within(dns).queryByRole("button", { name: "More actions for app.example.com move" });
      if (role === Role.ADMIN && more) {
        await user.click(more);
        const release = await screen.findByRole("menuitem", { name: "Release DNS management" });
        await user.click(release);
        expect(await screen.findByRole("dialog", { name: "Review plan" })).toBeVisible();
        expect(planMove).toHaveBeenCalledWith(
          expect.objectContaining({ domain: "app.example.com", action: DnsProviderMoveAction.RELEASE }),
          expect.anything(),
        );
      } else if (role === Role.ADMIN) {
        throw new Error("the release action is missing");
      } else {
        expect(more).not.toBeInTheDocument();
      }
    });

    it.each([
      { role: Role.ADMIN, waiting: true, button: false },
      { role: Role.ADMIN, waiting: false, button: true },
      { role: Role.VIEWER, waiting: false, button: false },
    ])("shows the DNSSEC deadline and gates the signing action for $role", async ({ role, waiting, button }) => {
      const path = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        dnsMove: {
          phase: DnsMovePhase.DUAL_PUBLISHED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          dnssecActive: true,
          canDisableDnssec: !waiting,
          dnssecReadyAt: waiting ? timestampFromDate(new Date(Date.now() + 28 * 3600 * 1000)) : undefined,
          detailCode: waiting ? DnsMoveDetailCode.DNSSEC_QUIET_WAIT : DnsMoveDetailCode.DNSSEC_CAN_DISABLE,
        },
      });
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          auth: { getAuthState: () => authState({ user: { ...mira, role } }) },
          domains: { getTrafficPath: () => ({ path }) },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      if (waiting) expect(within(dns).getByText(/DNSSEC can be turned off in 1 d 4 h ·/)).toBeVisible();
      else expect(within(dns).getByText(/The DS record has cleared/)).toBeVisible();
      const disable = within(dns).queryByRole("button", { name: "Turn off DNSSEC" });
      if (button) expect(disable).toBeVisible();
      else expect(disable).not.toBeInTheDocument();
    });

    it("offers Cancel and release new records when destination is unreadable, and Take over and replace on destination conflict (D4, D5, D18)", async () => {
      const user = userEvent.setup();
      // 1. D5: Unreadable destination offers Cancel and release new records.
      const planCancelRel = vi.fn(() => ({
        change: create(ChangeSchema, {
          id: "chg_cancel_rel",
          summary: "Cancel moving app.example.com DNS to Hetzner and release new records",
          state: ChangeState.PLANNED,
          plan: { fingerprint: "fp_crel", hostAccess: true },
        }),
      }));
      const unreadableDst = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare" },
        dnsMove: {
          phase: DnsMovePhase.PLANNED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canCancel: true,
          canFinish: false,
          toUnreadable: true,
          detailCode: DnsMoveDetailCode.DESTINATION_UNREADABLE,
        },
      });
      const r1 = renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: { getTrafficPath: () => ({ path: unreadableDst }), planDnsProviderMove: planCancelRel },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns).getByText("Moving to Hetzner · destination unreadable")).toBeVisible();
      await user.click(within(dns).getByRole("button", { name: "More actions for app.example.com move" }));
      await user.click(await screen.findByRole("menuitem", { name: "Cancel and release new records" }));
      await waitFor(() => {
        expect(planCancelRel).toHaveBeenCalledWith(
          expect.objectContaining({
            domain: "app.example.com",
            action: DnsProviderMoveAction.CANCEL,
            releaseWithoutDelete: true,
          }),
          expect.anything(),
        );
      });
      r1.unmount();

      // 2. D4: Destination conflict on Start offers Take over and replace and sends takesOver.
      let attempt = 0;
      const planStart = vi.fn((_req: { takesOver?: Array<{ recordId: string }> }) => {
        attempt++;
        if (attempt === 1) {
          throw new ConnectError("conflict", Code.FailedPrecondition, {
            "dockwell-error": "dns_move_destination_conflict",
            "dockwell-domain": "app.example.com",
            "dockwell-to-provider": "hetzner",
            "dockwell-to-provider-kind": "hetzner",
            "dockwell-conflict-records": JSON.stringify([{ id: "hz-rec-1", type: "A", content: "198.51.100.99" }]),
          });
        }
        return {
          change: create(ChangeSchema, {
            id: "chg_takeover",
            summary: "Start moving app.example.com DNS from Cloudflare to Hetzner",
            state: ChangeState.PLANNED,
            plan: { fingerprint: "fp_take", hostAccess: true },
          }),
        };
      });
      const readyPath = {
        ...kept,
        environmentId: "env_prod",
        entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare" },
      };
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: {
            getTrafficPath: () => ({ path: readyPath }),
            listDnsProviders: () => ({
              providers: [
                {
                  id: "dnp_cf",
                  name: "cloudflare",
                  provider: "cloudflare",
                  zones: ["example.com"],
                  everyProject: true,
                },
                { id: "dnp_hz", name: "hetzner", provider: "hetzner", zones: ["example.com"], everyProject: true },
              ],
            }),
            planDnsProviderMove: planStart,
          },
          resources: {
            listResources: (req) => ({
              resources:
                req.kind === "environment"
                  ? [{ id: "env_prod", resource: { kind: "environment", scope: "prj_1", name: "production" } }]
                  : [{ id: "prj_1", resource: { kind: "project", name: "default" } }],
            }),
          },
        },
      );
      const dns2 = await screen.findByRole("listitem", { name: "DNS" });
      await user.click(await within(dns2).findByRole("button", { name: "Move to Hetzner DNS" }));
      const takeoverBtn = await screen.findByRole("button", { name: "Take over and replace" });
      expect(screen.getByText(/A 198\.51\.100\.99/)).toBeVisible();
      await user.click(takeoverBtn);
      await waitFor(() => {
        expect(planStart).toHaveBeenCalledTimes(2);
      });
      expect(planStart.mock.calls[1]?.[0]).toMatchObject({
        domain: "app.example.com",
        action: DnsProviderMoveAction.START,
        dnsProvider: "hetzner",
        takesOver: [expect.objectContaining({ recordId: "hz-rec-1" })],
      });
    });

    it.each([
      { role: Role.ADMIN, follows: true },
      { role: Role.ADMIN, follows: false },
      { role: Role.VIEWER, follows: false },
    ])(
      "says which provider renews a released domain's certificate, with Renew through for $role (follows $follows)",
      async ({ role, follows }) => {
        const user = userEvent.setup();
        const planMove = vi.fn(() => ({
          change: create(ChangeSchema, {
            id: "chg_renew",
            summary: "Renew HTTPS for app.example.com through Hetzner",
            state: ChangeState.PLANNED,
            plan: {
              fingerprint: "fp_renew",
              hostAccess: true,
              summary: { change: 1 },
              resources: [
                {
                  id: "rte_app",
                  resource: { kind: "route", scope: "env_prod", name: "app" },
                  action: PlanAction.UPDATE,
                  servers: ["srv_1"],
                },
              ],
            },
          }),
        }));
        const path = create(TrafficPathSchema, {
          ...kept,
          environmentId: "env_prod",
          entry: { pointAt: ["192.0.2.1", "192.0.2.2"], records: [] },
          certificateRenewal: {
            provider: "cloudflare",
            providerKind: "cloudflare",
            delegatedProvider: "hetzner",
            delegatedProviderKind: "hetzner",
            checked: true,
            follows,
          },
        });
        renderWithApi(
          <ChangeSheetProvider>
            <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
          </ChangeSheetProvider>,
          {
            auth: { getAuthState: () => authState({ user: { ...mira, role } }) },
            domains: { getTrafficPath: () => ({ path }), planDnsProviderMove: planMove },
          },
        );
        const dns = await screen.findByRole("listitem", { name: "DNS" });
        if (follows) {
          expect(within(dns).getByText("HTTPS renews through Hetzner")).toBeVisible();
          expect(within(dns).getByText(/Public DNS points at Hetzner, so renewal follows it/)).toBeVisible();
        } else {
          expect(within(dns).getByText("HTTPS renews through Cloudflare · public DNS points at Hetzner")).toBeVisible();
        }
        const renew = within(dns).queryByRole("button", { name: "Renew through Hetzner" });
        if (role !== Role.ADMIN) {
          expect(renew).not.toBeInTheDocument();
          expect(
            within(dns).getByText(
              "Renewal through Cloudflare fails until an install admin has it renew through Hetzner.",
            ),
          ).toBeVisible();
          return;
        }
        if (!renew) throw new Error("the Renew through action is missing");
        await user.click(renew);
        expect(await screen.findByRole("dialog", { name: "Review plan" })).toBeVisible();
        expect(planMove).toHaveBeenCalledWith(
          expect.objectContaining({
            domain: "app.example.com",
            action: DnsProviderMoveAction.MOVE_CERTIFICATE_PROOF,
            dnsProvider: "hetzner",
          }),
          expect.anything(),
        );
      },
    );

    it("says renewal keeps its provider while public DNS can't be read, with Check again for an admin", async () => {
      const path = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: { pointAt: ["192.0.2.1"], records: [] },
        certificateRenewal: { provider: "hetzner", providerKind: "hetzner", checked: false },
      });
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
        domains: { getTrafficPath: () => ({ path }) },
      });
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns).getByText("HTTPS renews through Hetzner · can't read public DNS")).toBeVisible();
      expect(
        within(dns).getByText("Dockwell can't read public DNS now, so it keeps renewing through Hetzner."),
      ).toBeVisible();
      expect(within(dns).getByRole("button", { name: "Check again" })).toBeVisible();
    });

    it.each([
      {
        name: "the pinned connection no longer serves the project",
        renewal: { providerUnproven: true, delegatedProvider: "hetzner", delegatedProviderKind: "hetzner" },
        label: "HTTPS renews through Cloudflare · Cloudflare can't prove it for this project",
        detail:
          "Cloudflare can't prove this domain for its project now, so renewal fails. Add the project to Cloudflare under Integrations, or renew through Hetzner.",
        renew: ["Hetzner"],
      },
      {
        name: "the pinned connection can't prove it and public DNS points outside the project",
        renewal: {
          providerUnproven: true,
          delegatedProvider: "hetzner",
          delegatedProviderKind: "hetzner",
          delegatedOutside: true,
        },
        label: "HTTPS renews through Cloudflare · Cloudflare can't prove it for this project",
        detail:
          "Cloudflare can't prove this domain for its project now, and public DNS points at Hetzner, outside the project, so renewal fails. Add the project to Hetzner under Integrations.",
        renew: [],
      },
      {
        name: "the pinned connection can't prove it and two connections outside the project share the nameservers",
        renewal: {
          providerUnproven: true,
          delegatedProviderKind: "hetzner",
          delegatedOutside: true,
          delegatedAmbiguous: true,
          matchingProviders: ["hetzner-a", "hetzner-b"],
        },
        label: "HTTPS renews through Cloudflare · Cloudflare can't prove it for this project",
        detail:
          "Cloudflare can't prove this domain for its project now, and public DNS points at Hetzner (hetzner-a) or Hetzner (hetzner-b), outside the project, so renewal fails. Add the project to the one that holds the live zone under Integrations.",
        renew: [],
      },
      {
        name: "the pinned connection can't prove it and two connections for the project share the nameservers",
        renewal: {
          providerUnproven: true,
          delegatedProviderKind: "hetzner",
          delegatedAmbiguous: true,
          matchingProviders: ["hetzner-a", "hetzner-b"],
        },
        label: "HTTPS renews through Cloudflare · Cloudflare can't prove it for this project",
        detail:
          "Cloudflare can't prove this domain for its project now, so renewal fails. Renew through whichever of Hetzner (hetzner-a) and Hetzner (hetzner-b) holds the live zone.",
        renew: ["Hetzner (hetzner-a)", "Hetzner (hetzner-b)"],
      },
      {
        name: "two connections outside the project share the nameservers",
        renewal: {
          delegatedProviderKind: "hetzner",
          delegatedOutside: true,
          delegatedAmbiguous: true,
          matchingProviders: ["hetzner-a", "hetzner-b"],
        },
        label: "HTTPS renews through Cloudflare · public DNS points outside this project",
        detail:
          "Hetzner (hetzner-a) and Hetzner (hetzner-b) share the nameservers public DNS uses and don't serve this project, so renewal through Cloudflare fails. Add the project to the one that holds the live zone under Integrations.",
        renew: [],
      },
      {
        name: "public DNS points at a connected provider outside the project",
        renewal: { delegatedProvider: "hetzner", delegatedProviderKind: "hetzner", delegatedOutside: true },
        label: "HTTPS renews through Cloudflare · public DNS points at Hetzner",
        detail:
          "Public DNS points at Hetzner, which doesn't serve this project, so renewal through Cloudflare fails. Add the project to Hetzner under Integrations.",
        renew: [],
      },
    ])("says the true reason renewal fails when $name (R2)", async ({ renewal, label, detail, renew }) => {
      const path = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: { pointAt: ["192.0.2.1"], records: [] },
        certificateRenewal: { provider: "cloudflare", providerKind: "cloudflare", checked: true, ...renewal },
      });
      renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
        auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
        domains: { getTrafficPath: () => ({ path }) },
      });
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      expect(within(dns).getByText(label)).toBeVisible();
      expect(within(dns).getByText(detail)).toBeVisible();
      expect(within(dns).queryByText(/isn't connected to/)).toBeNull();
      expect(within(dns).getByRole("link", { name: "Open DNS connections" })).toBeVisible();
      expect(
        within(dns)
          .queryAllByRole("button", { name: /Renew through/ })
          .map((b) => b.textContent),
      ).toEqual(renew.map((through) => `Renew through ${through}`));
    });

    // P1: connections for the project holding different zones share the
    // nameservers public DNS uses. Traffic path names each and offers Renew
    // through on each, for an admin.
    it.each([Role.ADMIN, Role.VIEWER])("names the connections public DNS may use, for role %s", async (role) => {
      const user = userEvent.setup();
      const planMove = vi.fn(() => ({
        change: create(ChangeSchema, {
          id: "chg_renew",
          summary: "Renew HTTPS for app.example.com through hetzner-b",
          state: ChangeState.PLANNED,
          plan: {
            fingerprint: "fp_renew",
            hostAccess: true,
            summary: { change: 1 },
            resources: [
              {
                id: "rte_app",
                resource: { kind: "route", scope: "env_prod", name: "app" },
                action: PlanAction.UPDATE,
                servers: ["srv_1"],
              },
            ],
          },
        }),
      }));
      const path = create(TrafficPathSchema, {
        ...kept,
        environmentId: "env_prod",
        entry: { pointAt: ["192.0.2.1"], records: [] },
        certificateRenewal: {
          provider: "hetzner-c",
          providerKind: "hetzner",
          checked: true,
          delegatedProviderKind: "hetzner",
          delegatedAmbiguous: true,
          matchingProviders: ["hetzner", "hetzner-b"],
        },
      });
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          auth: { getAuthState: () => authState({ user: { ...mira, role } }) },
          domains: { getTrafficPath: () => ({ path }), planDnsProviderMove: planMove },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      expect(
        within(dns).getByText(
          "HTTPS renews through Hetzner (hetzner-c) · public DNS points at Hetzner (hetzner) or Hetzner (hetzner-b)",
        ),
      ).toBeVisible();
      expect(within(dns).queryByText(/Keep one connection/)).toBeNull();
      if (role !== Role.ADMIN) {
        expect(
          within(dns).getByText(
            "Hetzner (hetzner) and Hetzner (hetzner-b) share the nameservers public DNS uses, so renewal through Hetzner (hetzner-c) fails. An install admin can have it renew through the one that holds the live zone.",
          ),
        ).toBeVisible();
        expect(within(dns).queryByRole("button", { name: /Renew through/ })).toBeNull();
        return;
      }
      expect(
        within(dns).getByText(
          "Hetzner (hetzner) and Hetzner (hetzner-b) share the nameservers public DNS uses, so renewal through Hetzner (hetzner-c) fails. Renew through the one that holds the live zone.",
        ),
      ).toBeVisible();
      expect(within(dns).getByRole("button", { name: "Renew through Hetzner (hetzner)" })).toBeVisible();
      await user.click(within(dns).getByRole("button", { name: "Renew through Hetzner (hetzner-b)" }));
      expect(await screen.findByRole("dialog", { name: "Review plan" })).toBeVisible();
      expect(planMove).toHaveBeenCalledWith(
        expect.objectContaining({
          domain: "app.example.com",
          action: DnsProviderMoveAction.MOVE_CERTIFICATE_PROOF,
          dnsProvider: "hetzner-b",
        }),
        expect.anything(),
      );
    });

    // B2: untrusted custom certificate refusal during Start offers Use automatic
    // certificate for admins, opening SetCustomCertificate(clear: true).
    it("offers Use automatic certificate when Start refuses an untrusted custom certificate (B2)", async () => {
      const user = userEvent.setup();
      const setCustom = vi.fn((_req: unknown) => ({
        change: create(ChangeSchema, {
          id: "chg_clear_cert",
          summary: "Use automatic certificate for app.example.com",
          state: ChangeState.PLANNED,
          plan: { fingerprint: "fp_clear_cert" },
        }),
      }));
      const readyPath = {
        ...kept,
        oneServer: true,
        environmentId: "env_prod",
        entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare", proxied: true },
      };
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: {
            getTrafficPath: () => ({ path: readyPath }),
            listDnsProviders: () => ({
              providers: [
                {
                  id: "dnp_cf",
                  name: "cloudflare",
                  provider: "cloudflare",
                  zones: ["example.com"],
                  everyProject: true,
                },
                { id: "dnp_hz", name: "hetzner", provider: "hetzner", zones: ["example.com"], everyProject: true },
              ],
            }),
            planDnsProviderMove: () => {
              throw new ConnectError(
                "app.example.com's certificate at its server isn't trusted by browsers",
                Code.FailedPrecondition,
                {
                  "dockwell-error": "dns_move_untrusted_cert",
                  "dockwell-domain": "app.example.com",
                },
              );
            },
            setCustomCertificate: setCustom,
          },
          resources: {
            listResources: (req) => ({
              resources:
                req.kind === "environment"
                  ? [{ id: "env_prod", resource: { kind: "environment", scope: "prj_1", name: "production" } }]
                  : [{ id: "prj_1", resource: { kind: "project", name: "default" } }],
            }),
          },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      await user.click(await within(dns).findByRole("button", { name: "Move to Hetzner DNS" }));
      expect(await screen.findByText(/isn't trusted by browsers/)).toBeVisible();
      await user.click(await screen.findByRole("button", { name: "Use automatic certificate" }));
      await waitFor(() => expect(setCustom).toHaveBeenCalledTimes(1));
      expect(setCustom.mock.calls[0]?.[0]).toMatchObject({ domain: "app.example.com", clear: true });
    });

    // B7: single-server Traffic path says "Served from <server>" and hides the
    // mesh-off callout, fleet balancing facts and fleet-address replica issues.
    it("says Served from the server and hides fleet-only callouts and balancing for oneServer (B7)", () => {
      const oneServerPath = create(TrafficPathSchema, {
        ...kept,
        oneServer: true,
        mesh: false,
        ingress: kept.ingress.slice(0, 1),
        replicas: kept.replicas.slice(0, 1).map((r) => ({
          ...r,
          fleetAddressProblem: "Update the agent on hz-1 to check its replicas",
        })),
      });
      renderWithApi(<TrafficPathView path={oneServerPath} />, {});
      expect(screen.getByText("Served from web-1")).toBeVisible();
      expect(screen.queryByText("Each server sends to its own replicas")).toBeNull();
      expect(screen.queryByText("The fewest connections, in the same region first")).toBeNull();
      expect(screen.queryByText(/Update the agent on hz-1/)).toBeNull();
    });

    // C3 & C5: incomplete intermediate certificate refusal tells the operator to
    // upload intermediates, and Start waits with a short state until an automatic
    // certificate is issued.
    it("mentions intermediate certificates on incomplete chain and shows waiting state before automatic cert is issued (C3, C5)", async () => {
      const user = userEvent.setup();
      let step = 0;
      const readyPath = {
        ...kept,
        oneServer: true,
        environmentId: "env_prod",
        entry: { ...kept.entry, provider: "cloudflare", providerKind: "cloudflare", proxied: true },
      };
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          domains: {
            getTrafficPath: () => ({ path: readyPath }),
            listDnsProviders: () => ({
              providers: [
                {
                  id: "dnp_cf",
                  name: "cloudflare",
                  provider: "cloudflare",
                  zones: ["example.com"],
                  everyProject: true,
                },
                { id: "dnp_hz", name: "hetzner", provider: "hetzner", zones: ["example.com"], everyProject: true },
              ],
            }),
            planDnsProviderMove: () => {
              step += 1;
              if (step === 1) {
                throw new ConnectError("untrusted", Code.FailedPrecondition, {
                  "dockwell-error": "dns_move_untrusted_cert",
                  "dockwell-domain": "app.example.com",
                  "dockwell-cert-incomplete": "true",
                });
              }
              throw new ConnectError("not ready", Code.FailedPrecondition, {
                "dockwell-error": "dns_move_cert_not_ready",
                "dockwell-domain": "app.example.com",
              });
            },
          },
          resources: {
            listResources: (req) => ({
              resources:
                req.kind === "environment"
                  ? [{ id: "env_prod", resource: { kind: "environment", scope: "prj_1", name: "production" } }]
                  : [{ id: "prj_1", resource: { kind: "project", name: "default" } }],
            }),
          },
        },
      );
      const dns = await screen.findByRole("listitem", { name: "DNS" });
      await user.click(await within(dns).findByRole("button", { name: "Move to Hetzner DNS" }));
      expect(await screen.findByText(/Upload it with its intermediate certificates/)).toBeVisible();
      const closeButtons = screen.getAllByRole("button", { name: "Close" });
      const topClose = closeButtons[closeButtons.length - 1];
      if (!topClose) throw new Error("expected Close button");
      await user.click(topClose);

      await user.click(await within(dns).findByRole("button", { name: "Move to Hetzner DNS" }));
      expect(
        await screen.findByText(
          "Waiting for app.example.com's automatic certificate to be issued. Start the move once it's ready.",
        ),
      ).toBeVisible();
    });

    // C4 & C6: awaited servers held during a fleet unproxy move say added when
    // the move ends, and NO_LIVE_IPV4 explains why Finish waits.
    it("says an awaited server waits for the move to end (C4) and localizes NO_LIVE_IPV4 (C6)", () => {
      const path = create(TrafficPathSchema, {
        ...kept,
        awaiting: [{ serverId: "srv_3", serverName: "web-3", reason: TrafficAwaitedReason.DNS_MOVE }],
        dnsMove: {
          phase: DnsMovePhase.DELEGATED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          detailCode: DnsMoveDetailCode.NO_LIVE_IPV4,
          canFinish: false,
          canCancel: false,
        },
      });
      renderWithApi(<TrafficPathView path={path} />, {});
      expect(screen.getByText("Back · added when the move ends")).toBeVisible();
      expect(screen.queryByText(/within a minute/)).toBeNull();
      expect(
        screen.getByText(
          "No serving server has a live public IPv4 record at Hetzner yet, so IPv4 visitors would get no answer once Cloudflare's proxy is removed.",
        ),
      ).toBeVisible();
    });

    // ADR 0138, section 8, part d1: Traffic path says which provider renews
    // single-domain DNS-01 certificates during an active move, and why.
    it.each([
      {
        name: "on source before switch",
        provider: "cloudflare",
        kind: "cloudflare",
        reason: TrafficDnsMoveRenewal_Reason.ON_SOURCE,
        handedOff: false,
        want: "Renews through Cloudflare · public DNS still points at Cloudflare",
      },
      {
        name: "handed off to destination during quiet period",
        provider: "hetzner",
        kind: "hetzner",
        reason: TrafficDnsMoveRenewal_Reason.DELEGATED_TO_DESTINATION,
        handedOff: true,
        want: "Renews through Hetzner · public DNS points at Hetzner",
      },
      {
        name: "handed back after flip to source",
        provider: "cloudflare",
        kind: "cloudflare",
        reason: TrafficDnsMoveRenewal_Reason.RETURNED_TO_SOURCE,
        handedOff: false,
        want: "Renews through Cloudflare · public DNS moved back to Cloudflare",
      },
      {
        name: "delegation unsettled",
        provider: "cloudflare",
        kind: "cloudflare",
        reason: TrafficDnsMoveRenewal_Reason.DELEGATION_UNSETTLED,
        handedOff: false,
        want: "Renews through Cloudflare · public DNS doesn't agree on Hetzner yet",
      },
      {
        name: "delegation unsettled while held on destination (D3)",
        provider: "hetzner",
        kind: "hetzner",
        reason: TrafficDnsMoveRenewal_Reason.DELEGATION_UNSETTLED,
        handedOff: true,
        want: "Renews through Hetzner · public DNS doesn't agree yet",
      },
      {
        name: "delegation unavailable on source",
        provider: "cloudflare",
        kind: "cloudflare",
        reason: TrafficDnsMoveRenewal_Reason.DELEGATION_UNAVAILABLE,
        handedOff: false,
        want: "Renews through Cloudflare · can't read public DNS now",
      },
      {
        name: "delegation unavailable kept on destination (D4)",
        provider: "hetzner",
        kind: "hetzner",
        reason: TrafficDnsMoveRenewal_Reason.DELEGATION_UNAVAILABLE,
        handedOff: true,
        want: "Renews through Hetzner · can't read public DNS now",
      },
      {
        name: "switched during finishing",
        provider: "hetzner",
        kind: "hetzner",
        reason: TrafficDnsMoveRenewal_Reason.SWITCHED,
        handedOff: true,
        want: "Renews through Hetzner · the domain moved to Hetzner",
      },
      {
        name: "cancelling",
        provider: "cloudflare",
        kind: "cloudflare",
        reason: TrafficDnsMoveRenewal_Reason.CANCELLING,
        handedOff: false,
        want: "Renews through Cloudflare · the move was cancelled",
      },
    ])("shows active-move DNS-01 renewal line: $name (d1)", ({ provider, kind, reason, handedOff, want }) => {
      const path = create(TrafficPathSchema, {
        ...kept,
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          certificateRenewal: { provider, providerKind: kind, reason, handedOff },
        },
      });
      renderWithApi(<TrafficPathView path={path} />, {});
      expect(screen.getByText(want)).toBeVisible();
    });

    it("shows Can't renew badge and role-appropriate fix when destination is unreachable or unauthorized (D6)", () => {
      const unreachable = create(TrafficPathSchema, {
        ...kept,
        dnsMove: {
          phase: DnsMovePhase.DELEGATED,
          fromProvider: "cf-old",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "cf-new",
          toProviderKind: "cloudflare",
          toZone: "example.com",
          certificateRenewal: {
            provider: "cf-new",
            providerKind: "cloudflare",
            reason: TrafficDnsMoveRenewal_Reason.DESTINATION_UNAVAILABLE,
            handedOff: true,
          },
        },
      });
      const adminActions = {
        moveTargets: [],
        mayMoveDns: true,
        mayForceCheck: true,
        checkingMove: false,
        onStart: vi.fn(),
        onPickTarget: vi.fn(),
        onCheckMove: vi.fn(),
        onCancel: vi.fn(),
        onFinish: vi.fn(),
      };
      const viewerActions = { ...adminActions, mayMoveDns: false, mayForceCheck: false };

      const r1 = renderWithApi(<TrafficPathView path={unreachable} dnsMoveActions={adminActions} />, {});
      expect(screen.getByText("Can't renew through Cloudflare (cf-new)")).toBeVisible();
      expect(
        screen.getByText("Public DNS points at Cloudflare (cf-new), but Dockwell can't reach it, so renewal can fail."),
      ).toBeVisible();
      expect(screen.getByRole("link", { name: "Open DNS connections" })).toBeVisible();
      r1.unmount();

      const r2 = renderWithApi(<TrafficPathView path={unreachable} dnsMoveActions={viewerActions} />, {});
      expect(screen.getByText("Can't renew through Cloudflare (cf-new)")).toBeVisible();
      expect(
        screen.getByText(
          "Public DNS points at Cloudflare (cf-new), but Dockwell can't reach it, so renewal can fail. An install admin can fix it under Integrations.",
        ),
      ).toBeVisible();
      expect(screen.queryByRole("link", { name: "Open DNS connections" })).not.toBeInTheDocument();
      r2.unmount();

      const unauthorized = create(TrafficPathSchema, {
        ...kept,
        dnsMove: {
          phase: DnsMovePhase.DELEGATED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          certificateRenewal: {
            provider: "hetzner",
            providerKind: "hetzner",
            reason: TrafficDnsMoveRenewal_Reason.DESTINATION_UNAVAILABLE,
            handedOff: false,
          },
        },
      });
      const r3 = renderWithApi(<TrafficPathView path={unauthorized} dnsMoveActions={adminActions} />, {});
      expect(screen.getByText("Can't renew through Hetzner")).toBeVisible();
      expect(
        screen.getByText(
          "Public DNS points at Hetzner, which can't prove this domain for its project, so renewal fails.",
        ),
      ).toBeVisible();
      expect(screen.getByRole("link", { name: "Open DNS connections" })).toBeVisible();
      r3.unmount();

      renderWithApi(<TrafficPathView path={unauthorized} dnsMoveActions={viewerActions} />, {});
      expect(screen.getByText("Can't renew through Hetzner")).toBeVisible();
      expect(
        screen.getByText(
          "Public DNS points at Hetzner, which can't prove this domain for its project, so renewal fails. An install admin can fix it under Integrations.",
        ),
      ).toBeVisible();
      expect(screen.queryByRole("link", { name: "Open DNS connections" })).not.toBeInTheDocument();
    });

    it("previews a multi-domain zone batch, enforces cross-project permissions, and lets an unjoined domain join", async () => {
      const user = userEvent.setup();
      const basePath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "hz-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
      });
      const hz = create(DnsProviderInfoSchema, {
        id: "dnp_hz",
        name: "hetzner",
        provider: "hetzner",
        zones: ["example.com"],
      });
      const onStart = vi.fn();
      const onJoinBatch = vi.fn();
      const preview = create(DnsZoneBatchPreviewSchema, {
        zone: "example.com",
        domains: ["api.example.com", "app.example.com"],
        canAct: true,
      });

      const r1 = renderWithApi(
        <TrafficPathView
          path={basePath}
          dnsMoveActions={{
            moveTargets: [hz],
            mayMoveDns: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
            onJoinBatch,
            zoneBatchPreview: preview,
          }}
        />,
        {},
      );
      expect(
        screen.getByText("Moves 2 domains in example.com together: api.example.com, app.example.com."),
      ).toBeVisible();
      // Z5: never offer "Move this domain only" when siblings share the zone.
      expect(screen.queryByRole("button", { name: "Move this domain only" })).not.toBeInTheDocument();
      await user.click(screen.getByRole("button", { name: "Move zone example.com to Hetzner DNS" }));
      expect(onStart).toHaveBeenCalledWith("hetzner", { zoneBatch: true });
      r1.unmount();

      // Without access to every project in the zone, the zone move button is disabled with a clear note.
      const restricted = create(DnsZoneBatchPreviewSchema, {
        zone: "example.com",
        domains: ["app.example.com"],
        hiddenDomains: 1,
        canAct: false,
      });
      const r2 = renderWithApi(
        <TrafficPathView
          path={basePath}
          dnsMoveActions={{
            moveTargets: [hz],
            mayMoveDns: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
            zoneBatchPreview: restricted,
          }}
        />,
        {},
      );
      expect(screen.getByRole("button", { name: "Move zone example.com to Hetzner DNS" })).toBeDisabled();
      expect(
        screen.getByText(
          "Moving all 2 domains in example.com needs an install admin or access to every project in the zone.",
        ),
      ).toBeVisible();
      r2.unmount();

      // An unjoined domain sees an active batch and can join it.
      const activePreview = create(DnsZoneBatchPreviewSchema, {
        zone: "example.com",
        activeBatchId: "dmb_1",
        activeToProvider: "hetzner",
        activeToProviderKind: "hetzner",
        canAct: true,
      });
      renderWithApi(
        <TrafficPathView
          path={basePath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
            onJoinBatch,
            zoneBatchPreview: activePreview,
          }}
        />,
        {},
      );
      expect(screen.getByText("example.com is moving to Hetzner.")).toBeVisible();
      await user.click(screen.getByRole("button", { name: "Add to example.com move" }));
      expect(onJoinBatch).toHaveBeenCalledWith("dmb_1");
    });

    it("shows an active zone batch with clickable members, nameservers once, per-member release, Z1/Z6 holds, and Z5 standalone sibling hold", async () => {
      const user = userEvent.setup();
      const onSelectDomain = vi.fn();
      const onJoinBatch = vi.fn();
      const onFinish = vi.fn();
      const onCancel = vi.fn();
      const onReleaseDns = vi.fn();
      const onStart = vi.fn();
      const baseBatch = {
        id: "dmb_zone1",
        zone: "example.com",
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
        phase: DnsMovePhase.DUAL_PUBLISHED,
        canCancel: true,
        canAct: true,
        expectedNameservers: ["hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"],
        manualZoneDomains: ["mail.example.com"],
        hiddenMembers: 1,
        members: [
          { domain: "app.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, canCancel: true },
          { domain: "api.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, oneServer: true, canCancel: true },
        ],
      };
      const baseDnsMove = {
        phase: DnsMovePhase.DUAL_PUBLISHED,
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        fromZone: "example.com",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
        toZone: "example.com",
        expectedNameservers: ["hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"],
        canCancel: true,
        batch: baseBatch,
      };
      const batchPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "hz-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
        dnsMove: baseDnsMove,
      });

      const r1 = renderWithApi(
        <TrafficPathView
          path={batchPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            mayForceCheck: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel,
            onFinish,
            onReleaseDns,
            onJoinBatch,
            onSelectDomain,
          }}
        />,
        {},
      );
      expect(screen.getByText("Zone move · example.com to Hetzner · 3 domains")).toBeVisible();
      expect(screen.getByText("Waiting for delegation")).toBeVisible();
      for (const badge of screen.getAllByText("Records live")) {
        expect(badge.closest(".dw-status")).toHaveClass("dw-tone-healthy");
      }
      expect(screen.getByText("+1 domain in another project")).toBeVisible();
      expect(screen.getByText("Set these nameservers for example.com at your registrar")).toBeVisible();
      expect(screen.getAllByRole("button", { name: "Copy nameservers" })).toHaveLength(1);
      // Z5: manual-DNS domains in the zone are noted on the nameserver step.
      expect(
        screen.getByText(
          "Copy the DNS records for manual domains in example.com (mail.example.com) to Hetzner before switching nameservers.",
        ),
      ).toBeVisible();
      await user.click(screen.getByRole("button", { name: "api.example.com" }));
      expect(onSelectDomain).toHaveBeenCalledWith("api.example.com");
      // Z4: Traffic path offers Release for the inspected member only inside the More menu.
      await user.click(screen.getByRole("button", { name: "More actions for example.com move" }));
      await user.click(await screen.findByRole("menuitem", { name: "Release DNS management for app.example.com" }));
      expect(onReleaseDns).toHaveBeenCalledTimes(1);
      await user.click(screen.getByRole("button", { name: "More actions for example.com move" }));
      await user.click(await screen.findByRole("menuitem", { name: "Cancel move" }));
      expect(onCancel).toHaveBeenCalledWith(false);
      r1.unmount();

      // Z1 + Z6: unjoined domains (one joinable, one hidden in another project) withhold Copy nameservers,
      // show who-can-act for the rest, and size the Add button to joinableUnjoined.
      const unjoinedPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: batchPath.entry,
        ingress: batchPath.ingress,
        dnsMove: {
          ...baseDnsMove,
          expectedNameservers: [],
          batch: {
            ...baseBatch,
            expectedNameservers: [],
            unjoinedDomains: ["blog.example.com"],
            hiddenUnjoined: 1,
            canJoin: true,
            joinableUnjoined: 1,
            detailCode: DnsMoveDetailCode.BATCH_UNJOINED_DOMAINS,
          },
        },
      });
      const rUnjoined = renderWithApi(
        <TrafficPathView
          path={unjoinedPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            mayForceCheck: false,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel,
            onFinish,
            onJoinBatch,
            onSelectDomain,
          }}
        />,
        {},
      );
      expect(screen.getByText("Waiting for 2 domains to join")).toBeVisible();
      expect(screen.queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
      expect(screen.getByText(/Add 2 more domains in example\.com still on Cloudflare/)).toBeVisible();
      expect(
        screen.getByText(
          "Ask an install admin or someone with access to the remaining projects in example.com to add the rest.",
        ),
      ).toBeVisible();
      await user.click(screen.getByRole("button", { name: "Add 1 domain to move" }));
      expect(onJoinBatch).toHaveBeenCalledWith("dmb_zone1");
      rUnjoined.unmount();

      // Z6: when no unjoined domain is in a project the caller can act on, hide the Add button.
      const hiddenUnjoinedPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: batchPath.entry,
        ingress: batchPath.ingress,
        dnsMove: {
          ...baseDnsMove,
          expectedNameservers: [],
          batch: {
            ...baseBatch,
            expectedNameservers: [],
            unjoinedDomains: [],
            hiddenUnjoined: 1,
            canJoin: false,
            joinableUnjoined: 0,
            detailCode: DnsMoveDetailCode.BATCH_UNJOINED_DOMAINS,
          },
        },
      });
      const rHidden = renderWithApi(
        <TrafficPathView
          path={hiddenUnjoinedPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel,
            onFinish,
            onJoinBatch,
            onSelectDomain,
          }}
        />,
        {},
      );
      expect(screen.queryByRole("button", { name: /Add .* domain/ })).not.toBeInTheDocument();
      expect(screen.queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
      expect(
        screen.getByText(
          "Ask an install admin or someone with access to the remaining projects in example.com to add them to this move.",
        ),
      ).toBeVisible();
      rHidden.unmount();

      // Z1: a tunnel domain added mid-batch holds Copy nameservers and names the fix.
      const tunnelBlockedPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: batchPath.entry,
        ingress: batchPath.ingress,
        dnsMove: {
          ...baseDnsMove,
          expectedNameservers: [],
          batch: {
            ...baseBatch,
            expectedNameservers: [],
            blockedZoneDomains: ["tun.example.com"],
            blockedByTunnel: true,
            detailCode: DnsMoveDetailCode.BATCH_BLOCKED_BY_TUNNEL,
          },
        },
      });
      const rTunnel = renderWithApi(
        <TrafficPathView
          path={tunnelBlockedPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel,
            onFinish,
            onSelectDomain,
          }}
        />,
        {},
      );
      expect(screen.getByText("Blocked by 1 domain in the zone")).toBeVisible();
      expect(screen.queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
      expect(
        screen.getByText(
          "Nameserver switch is held because tun.example.com uses a Cloudflare tunnel on Cloudflare. Move it off the tunnel or remove its route before switching nameservers.",
        ),
      ).toBeVisible();
      rTunnel.unmount();

      // Z5: a standalone single-domain move in a zone with siblings withholds Copy nameservers
      // and offers Move zone instead.
      const standaloneSiblingPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: batchPath.entry,
        ingress: batchPath.ingress,
        dnsMove: {
          phase: DnsMovePhase.DUAL_PUBLISHED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canCancel: true,
          siblingZoneDomains: ["api.example.com"],
          canStartZoneBatch: true,
          detailCode: DnsMoveDetailCode.BATCH_UNJOINED_DOMAINS,
        },
      });
      const rSolo = renderWithApi(
        <TrafficPathView
          path={standaloneSiblingPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel,
            onFinish,
            onSelectDomain,
          }}
        />,
        {},
      );
      expect(screen.queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
      expect(
        screen.getByText(
          "Switching example.com's nameservers now would take api.example.com offline because they are still on Cloudflare.",
        ),
      ).toBeVisible();
      await user.click(screen.getByRole("button", { name: "Move zone example.com to Hetzner" }));
      expect(onStart).toHaveBeenCalledWith("hetzner", { zoneBatch: true });
      rSolo.unmount();

      // Blocking member holds Finish and explains why; verified batch offers Finish move.
      const blocked = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "hz-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canFinish: true,
          canCancel: false,
          batch: {
            id: "dmb_zone1",
            zone: "example.com",
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            phase: DnsMovePhase.DELEGATED,
            canFinish: false,
            canCancel: false,
            canAct: true,
            blockingDomain: "api.example.com",
            detailCode: DnsMoveDetailCode.AUTH_NO_RECORDS,
            detailNameserver: "oxygen.ns.hetzner.com",
            detailRecordType: "A",
            members: [
              { domain: "app.example.com", phase: DnsMovePhase.VERIFIED, canFinish: true },
              { domain: "api.example.com", phase: DnsMovePhase.DELEGATED, oneServer: true, hasGap: true },
            ],
          },
        },
      });
      renderWithApi(
        <TrafficPathView
          path={blocked}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel,
            onFinish,
            onSelectDomain,
          }}
        />,
        {},
      );
      expect(screen.getByText("oxygen.ns.hetzner.com returned no A records for api.example.com yet.")).toBeVisible();
      expect(screen.queryByRole("button", { name: "Finish move" })).not.toBeInTheDocument();
      expect(screen.queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
    });

    it("plans per-member Release without batch args from TrafficPathSheet (Z4)", async () => {
      const user = userEvent.setup();
      const planned = vi.fn(() => ({
        change: create(ChangeSchema, {
          id: "chg_rel_member",
          summary: "Release DNS management for app.example.com",
          state: ChangeState.PLANNED,
        }),
      }));
      const batchPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "hz-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.DUAL_PUBLISHED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canCancel: true,
          batch: {
            id: "dmb_z4",
            zone: "example.com",
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            phase: DnsMovePhase.DUAL_PUBLISHED,
            canCancel: true,
            canAct: true,
            members: [
              { domain: "app.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, canCancel: true },
              { domain: "api.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, oneServer: true, canCancel: true },
            ],
          },
        },
      });
      renderWithApi(
        <ChangeSheetProvider>
          <TrafficPathSheet domain="app.example.com" onClose={() => {}} />
        </ChangeSheetProvider>,
        {
          auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
          domains: {
            getTrafficPath: () => ({ path: batchPath }),
            planDnsProviderMove: planned,
          },
        },
      );
      await user.click(await screen.findByRole("button", { name: "More actions for example.com move" }));
      await user.click(await screen.findByRole("menuitem", { name: "Release DNS management for app.example.com" }));
      await waitFor(() => expect(planned).toHaveBeenCalledTimes(1));
      expect(planned).toHaveBeenCalledWith(
        expect.objectContaining({
          domain: "app.example.com",
          action: DnsProviderMoveAction.RELEASE,
          zoneBatch: false,
          batchId: "",
        }),
        expect.anything(),
      );
    });

    it("surfaces other-connection holds, unreadable zone receipts, Start preview notice and post-switch unjoined alert (Y1, Y2)", () => {
      const baseEntry = {
        provider: "cloudflare",
        providerKind: "cloudflare",
        zone: "example.com",
        records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "hz-1" }],
      };
      const actions = {
        moveTargets: [],
        mayMoveDns: true,
        checkingMove: false,
        onStart: vi.fn(),
        onPickTarget: vi.fn(),
        onCheckMove: vi.fn(),
        onCancel: vi.fn(),
        onFinish: vi.fn(),
        onJoinBatch: vi.fn(),
        onSelectDomain: vi.fn(),
      };

      // Y1: batch held by another connection to the same Cloudflare zone ID.
      const otherConnPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: baseEntry,
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.DUAL_PUBLISHED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canCancel: true,
          batch: {
            id: "dmb_y1",
            zone: "example.com",
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            phase: DnsMovePhase.DUAL_PUBLISHED,
            canCancel: true,
            canAct: true,
            blockedZoneDomains: ["blog.example.com"],
            blockedByOtherConnection: true,
            blockedOtherConnection: "cloudflare-b",
            detailCode: DnsMoveDetailCode.BATCH_BLOCKED_BY_OTHER_CONNECTION,
            members: [
              { domain: "app.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, canCancel: true },
              { domain: "api.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, oneServer: true, canCancel: true },
            ],
          },
        },
      });
      const r1 = renderWithApi(<TrafficPathView path={otherConnPath} dnsMoveActions={actions} />, {});
      expect(screen.queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
      expect(
        screen.getByText(
          "blog.example.com publishes through cloudflare-b, another connection to example.com. Publish it through cloudflare to add it to the move.",
        ),
      ).toBeVisible();
      r1.unmount();

      // Y1: Start preview names other-connection domains before Start.
      const previewPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: baseEntry,
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
      });
      const rPrev = renderWithApi(
        <TrafficPathView
          path={previewPath}
          dnsMoveActions={{
            ...actions,
            moveTargets: [
              create(DnsProviderInfoSchema, {
                id: "dnp_hz",
                name: "hetzner",
                provider: "hetzner",
                zones: ["example.com"],
              }),
            ],
            zoneBatchPreview: create(DnsZoneBatchPreviewSchema, {
              zone: "example.com",
              domains: ["api.example.com", "app.example.com"],
              canAct: true,
              blockedOtherConnectionDomains: ["blog.example.com"],
              blockedOtherConnection: "cloudflare-b",
            }),
          }}
        />,
        {},
      );
      expect(
        screen.getByText(
          "blog.example.com publishes through cloudflare-b, another connection to example.com. Publish it through cloudflare to move it with the zone.",
        ),
      ).toBeVisible();
      rPrev.unmount();

      // Y2: verified batch with an unjoined domain shows critical post-switch callout and hides Finish.
      const postSwitchPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: baseEntry,
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canFinish: false,
          batch: {
            id: "dmb_y2",
            zone: "example.com",
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            phase: DnsMovePhase.VERIFIED,
            canFinish: false,
            canAct: true,
            canJoin: true,
            joinableUnjoined: 1,
            unjoinedDomains: ["late.example.com"],
            detailCode: DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH,
            members: [
              { domain: "app.example.com", phase: DnsMovePhase.VERIFIED, canFinish: true },
              { domain: "api.example.com", phase: DnsMovePhase.VERIFIED, oneServer: true, canFinish: true },
            ],
          },
        },
      });
      const r2 = renderWithApi(<TrafficPathView path={postSwitchPath} dnsMoveActions={actions} />, {});
      expect(screen.getByText("1 domain still on Cloudflare")).toBeVisible();
      expect(
        screen.getByText(
          "late.example.com is still on Cloudflare after example.com switched to Hetzner, so it doesn't resolve. Add it to this move or remove its route before finishing.",
        ),
      ).toBeVisible();
      expect(screen.queryByRole("button", { name: "Finish move" })).not.toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Add 1 domain to move" })).toBeVisible();
      r2.unmount();

      // X8: Start preview surfaces zoneRecordsUnreadable before Start.
      const rUnreadablePrev = renderWithApi(
        <TrafficPathView
          path={previewPath}
          dnsMoveActions={{
            ...actions,
            moveTargets: [
              create(DnsProviderInfoSchema, {
                id: "dnp_hz",
                name: "hetzner",
                provider: "hetzner",
                zones: ["example.com"],
              }),
            ],
            zoneBatchPreview: create(DnsZoneBatchPreviewSchema, {
              zone: "example.com",
              domains: ["app.example.com"],
              canAct: true,
              zoneRecordsUnreadable: true,
            }),
          }}
        />,
        {},
      );
      expect(
        screen.getByText(
          "Dockwell couldn't read DNS receipts or shared certificates for example.com to check the zone.",
        ),
      ).toBeVisible();
      rUnreadablePrev.unmount();

      // X4: standalone post-switch move with sibling hides Finish and shows critical post-switch callout.
      const standalonePostSwitch = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: baseEntry,
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canFinish: false,
          siblingZoneDomains: ["late.example.com"],
          detailCode: DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH,
        },
      });
      const rSoloPost = renderWithApi(<TrafficPathView path={standalonePostSwitch} dnsMoveActions={actions} />, {});
      expect(
        screen.getByText(
          "late.example.com is still on Cloudflare after example.com switched to Hetzner, so it doesn't resolve. Publish it through Hetzner, move the whole zone, or remove its route before finishing.",
        ),
      ).toBeVisible();
      expect(screen.queryByRole("button", { name: "Finish move" })).not.toBeInTheDocument();
      rSoloPost.unmount();

      // X5: post-switch batch blocked by another connection gives publish-through-Hetzner fix (never "Add it to").
      const postSwitchBlocked = create(TrafficPathSchema, {
        domain: "app.example.com",
        entry: baseEntry,
        ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canFinish: false,
          batch: {
            id: "dmb_x5",
            zone: "example.com",
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            phase: DnsMovePhase.VERIFIED,
            canFinish: false,
            canAct: true,
            blockedZoneDomains: ["blog.example.com"],
            blockedByOtherConnection: true,
            blockedOtherConnection: "cloudflare-b",
            detailCode: DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH,
            members: [{ domain: "app.example.com", phase: DnsMovePhase.VERIFIED, canFinish: true }],
          },
        },
      });
      const rX5 = renderWithApi(<TrafficPathView path={postSwitchBlocked} dnsMoveActions={actions} />, {});
      expect(
        screen.getByText(
          "blog.example.com publishes through cloudflare-b, another connection to example.com, and doesn't resolve after example.com switched to Hetzner. Publish it through Hetzner or remove its route before finishing.",
        ),
      ).toBeVisible();
      expect(screen.queryByRole("button", { name: "Finish move" })).not.toBeInTheDocument();
      rX5.unmount();
    });

    it("offers DNS moves on a ready Hetzner Cloud entry and renders entry records during the move (part e)", async () => {
      const user = userEvent.setup();
      const onStart = vi.fn();

      // 1. Pre-start on a ready Hetzner Load Balancer queries move targets and offers Move to Hetzner DNS.
      const readyLbPath = create(TrafficPathSchema, {
        domain: "lb.example.com",
        environmentId: "env_1",
        cloudEntry: {
          provider: "hetzner",
          name: "dw-lb-1",
          location: "fsn1",
          pool: "web",
          floatingIp: false,
          addresses: ["198.51.100.50", "2001:db8::50"],
        },
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [
            { type: "A", address: "198.51.100.50" },
            { type: "AAAA", address: "2001:db8::50" },
          ],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
      });
      const rPre = renderWithApi(
        <TrafficPathView
          path={readyLbPath}
          dnsMoveActions={{
            moveTargets: [
              create(DnsProviderInfoSchema, {
                name: "hetzner",
                provider: "hetzner",
                zones: ["example.com"],
              }),
            ],
            mayMoveDns: true,
            mayForceCheck: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
          }}
        />,
        {},
      );
      expect(screen.getByText("Hetzner load balancer · fsn1 · web")).toBeVisible();
      expect(screen.getByText("Cloudflare, zone example.com")).toBeVisible();
      expect(screen.getByText("198.51.100.50")).toBeVisible();
      expect(screen.getByText("2001:db8::50")).toBeVisible();
      const moveBtn = screen.getByRole("button", { name: "Move to Hetzner DNS" });
      await user.click(moveBtn);
      expect(onStart).toHaveBeenCalledWith("hetzner");
      rPre.unmount();

      // 2. Active move on a Hetzner Floating IPv4 domain renders the move card (NOT shadowed by cloudEntry),
      //    labels the entry A record as "Hetzner floating IP", and shows direct server AAAA records beside it.
      const movingFipPath = create(TrafficPathSchema, {
        domain: "fip.example.com",
        environmentId: "env_1",
        cloudEntry: {
          provider: "hetzner",
          name: "dw-fip-1",
          location: "fsn1",
          pool: "web",
          floatingIp: true,
          addresses: ["198.51.100.51"],
        },
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [
            { type: "A", address: "198.51.100.51" },
            { type: "AAAA", address: "2001:db8::10", serverId: "srv_1", serverName: "web-1" },
          ],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.DUAL_PUBLISHED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          expectedNameservers: ["helium.ns.hetzner.de", "hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"],
          canCancel: true,
          destinationEntry: {
            provider: "hetzner",
            providerKind: "hetzner",
            zone: "example.com",
            ttl: 60,
            records: [
              { type: "A", address: "198.51.100.51" },
              { type: "AAAA", address: "2001:db8::10", serverId: "srv_1", serverName: "web-1" },
            ],
          },
        },
      });
      const rMove = renderWithApi(
        <TrafficPathView
          path={movingFipPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            mayForceCheck: true,
            checkingMove: false,
            onStart: vi.fn(),
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
          }}
        />,
        {},
      );
      expect(screen.getByText("Hetzner floating IP · fsn1 · web")).toBeVisible();
      expect(screen.getByRole("button", { name: "Copy nameservers" })).toBeVisible();
      expect(screen.getAllByText("Hetzner floating IP")).toHaveLength(2);
      expect(screen.getAllByText("A 198.51.100.51")).toHaveLength(2);
      expect(screen.getAllByText("AAAA 2001:db8::10")).toHaveLength(2);
      expect(screen.getAllByText("web-1")).toHaveLength(3); // 2 DNS rows + 1 Ingress row
      rMove.unmount();

      // 3. pendingCloudEntry hides Move DNS provider actions in TrafficPathSheet.
      const pendingListDns = vi.fn(() => ({
        providers: [create(DnsProviderInfoSchema, { name: "hetzner", provider: "hetzner", zones: ["example.com"] })],
      }));
      const pendingPath = create(TrafficPathSchema, {
        domain: "lb.example.com",
        environmentId: "env_1",
        pendingCloudEntry: { provider: "hetzner", removalPending: true, cleanupNeeded: false },
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "web-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
      });
      const rPending = renderWithApi(<TrafficPathSheet domain="lb.example.com" onClose={() => {}} />, {
        auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
        domains: {
          getTrafficPath: () => ({ path: pendingPath }),
          listDnsProviders: pendingListDns,
        },
        servers: { listHetznerOptions: () => ({ connected: true }) },
      });
      await screen.findByText("Hetzner Cloud entry is being removed");
      expect(pendingListDns).not.toHaveBeenCalled();
      expect(screen.queryByRole("button", { name: /Move to|Move DNS provider/ })).toBeNull();
      rPending.unmount();

      // 4. E4: Switching entry (both cloudEntry and pendingCloudEntry set, not removalPending)
      //    hides Move buttons AND hides Remove Hetzner entry while showing setup state.
      const switchingPath = create(TrafficPathSchema, {
        domain: "lb.example.com",
        environmentId: "env_1",
        cloudEntry: {
          provider: "hetzner",
          name: "dw-lb-1",
          location: "fsn1",
          pool: "web",
          floatingIp: false,
          addresses: ["198.51.100.50"],
        },
        pendingCloudEntry: {
          provider: "hetzner",
          name: "dw-lb-1",
          location: "fsn1",
          pool: "web",
          removalPending: false,
          cleanupNeeded: false,
        },
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "198.51.100.50" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
      });
      const rSwitching = renderWithApi(<TrafficPathSheet domain="lb.example.com" onClose={() => {}} />, {
        auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
        domains: {
          getTrafficPath: () => ({ path: switchingPath }),
          listDnsProviders: pendingListDns,
        },
        servers: { listHetznerOptions: () => ({ connected: true }) },
      });
      await screen.findByText("Hetzner Cloud entry is being set up");
      expect(screen.getByText("Traffic is moving to the Hetzner Cloud entry.")).toBeVisible();
      expect(screen.queryByRole("button", { name: /Move to|Move DNS provider/ })).toBeNull();
      expect(screen.queryByRole("button", { name: /Remove Hetzner entry|Review entry removal/ })).toBeNull();
      rSwitching.unmount();

      // 5. E4: Cleanup entry points to Review entry removal (never tells the user to wait) and hides Move.
      const cleanupPath = create(TrafficPathSchema, {
        domain: "lb.example.com",
        environmentId: "env_1",
        pendingCloudEntry: { provider: "hetzner", removalPending: true, cleanupNeeded: true },
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "web-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
      });
      const rCleanup = renderWithApi(<TrafficPathSheet domain="lb.example.com" onClose={() => {}} />, {
        auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
        domains: {
          getTrafficPath: () => ({ path: cleanupPath }),
          listDnsProviders: pendingListDns,
        },
        servers: { listHetznerOptions: () => ({ connected: true }) },
      });
      await screen.findByText("Hetzner Cloud entry needs cleanup");
      expect(
        screen.getByText("Direct DNS carries traffic while the failed Hetzner Cloud entry waits for cleanup."),
      ).toBeVisible();
      expect(await screen.findByRole("button", { name: "Review entry removal" })).toBeVisible();
      expect(screen.queryByRole("button", { name: /Move to|Move DNS provider/ })).toBeNull();
      rCleanup.unmount();
    });

    it("renders Part (d2) shared wildcard certificates on zone batches, standalone holds, and single-domain previews", async () => {
      const user = userEvent.setup();

      // 1. Active zone batch carrying a visible wildcard cert + hidden wildcard cert:
      //    shows renewal provider & reason inside the batch list without duplicating the standalone renewal line.
      const batchCertPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        environmentId: "env_1",
        mesh: true,
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "web-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          certificateRenewal: {
            provider: "hetzner",
            providerKind: "hetzner",
            handedOff: true,
            reason: TrafficDnsMoveRenewal_Reason.DELEGATED_TO_DESTINATION,
            certificateName: "example-wild",
            certificateDomains: ["*.example.com"],
          },
          batch: {
            id: "dmb_wild",
            zone: "example.com",
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            phase: DnsMovePhase.VERIFIED,
            canAct: true,
            canFinish: false,
            members: [
              { domain: "app.example.com", phase: DnsMovePhase.VERIFIED, canFinish: false },
              { domain: "api.example.com", phase: DnsMovePhase.VERIFIED, canFinish: false },
            ],
            certificates: [
              {
                name: "example-wild",
                domains: ["*.example.com"],
                renewal: {
                  provider: "hetzner",
                  providerKind: "hetzner",
                  handedOff: true,
                  reason: TrafficDnsMoveRenewal_Reason.DELEGATED_TO_DESTINATION,
                  certificateName: "example-wild",
                  certificateDomains: ["*.example.com"],
                },
              },
            ],
            hiddenCertificates: 1,
          },
        },
      });
      const rBatch = renderWithApi(
        <TrafficPathView
          path={batchCertPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            mayForceCheck: true,
            checkingMove: false,
            onStart: vi.fn(),
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
          }}
        />,
        {},
      );
      const certList = screen.getByRole("list", { name: "Shared certificates in example.com move" });
      expect(within(certList).getByText("*.example.com")).toBeVisible();
      // Shown once inside the batch list, not duplicated by the standalone renewal paragraph.
      expect(screen.getAllByText("Renews through Hetzner · public DNS points at Hetzner")).toHaveLength(1);
      expect(within(certList).getByText("+1 shared certificate in another project")).toBeVisible();
      rBatch.unmount();

      // 2. Multi-zone certificate hold hides Copy nameservers and names the blocked certificate.
      const multiZonePath = create(TrafficPathSchema, {
        domain: "app.example.com",
        environmentId: "env_1",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "web-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.DUAL_PUBLISHED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          batch: {
            id: "dmb_multi",
            zone: "example.com",
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            phase: DnsMovePhase.DUAL_PUBLISHED,
            canAct: true,
            canCancel: true,
            detailCode: DnsMoveDetailCode.BATCH_BLOCKED_BY_MULTI_ZONE_CERT,
            expectedNameservers: ["hydrogen.ns.hetzner.com"],
            members: [{ domain: "app.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, canCancel: true }],
            blockedMultiZoneCertificates: ["multi-wild"],
          },
        },
      });
      const rMulti = renderWithApi(
        <TrafficPathView
          path={multiZonePath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            mayForceCheck: true,
            checkingMove: false,
            onStart: vi.fn(),
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
          }}
        />,
        {},
      );
      expect(screen.getByText("Blocked by multi-zone certificate")).toBeVisible();
      expect(screen.getByText(/Shared certificate multi-wild also covers names outside example\.com/)).toBeVisible();
      expect(screen.queryByRole("button", { name: "Copy nameservers" })).toBeNull();
      rMulti.unmount();

      // 3. Standalone move held by a shared wildcard certificate hides nameservers and offers Move zone.
      const onStart = vi.fn();
      const soloHoldPath = create(TrafficPathSchema, {
        domain: "solo.example.com",
        environmentId: "env_1",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "web-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.DUAL_PUBLISHED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          canCancel: true,
          detailCode: DnsMoveDetailCode.BATCH_WILDCARD_REQUIRES_BATCH,
          siblingCertificates: ["*.example.com"],
          canStartZoneBatch: true,
        },
      });
      const rSolo = renderWithApi(
        <TrafficPathView
          path={soloHoldPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            mayForceCheck: true,
            checkingMove: false,
            onStart,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
          }}
        />,
        {},
      );
      expect(
        screen.getByText(
          /Switching example\.com's nameservers outside a zone move would break renewals for shared certificate \*\.example\.com on Cloudflare/,
        ),
      ).toBeVisible();
      expect(screen.queryByRole("button", { name: "Copy nameservers" })).toBeNull();
      await user.click(screen.getByRole("button", { name: "Move zone example.com to Hetzner" }));
      expect(onStart).toHaveBeenCalledWith("hetzner", { zoneBatch: true });
      rSolo.unmount();

      // 4. Pre-Start single-domain zone with a wildcard certificate previews a zone move
      //    (both visible for install admin and hidden-count / disabled for non-admin).
      const previewPath = create(TrafficPathSchema, {
        domain: "solo.example.com",
        environmentId: "env_1",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "web-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
      });
      const previewTargets = [
        create(DnsProviderInfoSchema, {
          id: "dnp_hz",
          name: "hetzner",
          provider: "hetzner",
          zones: ["example.com"],
        }),
      ];
      const onStartPreview = vi.fn();
      const rPreview = renderWithApi(
        <TrafficPathView
          path={previewPath}
          dnsMoveActions={{
            moveTargets: previewTargets,
            mayMoveDns: true,
            mayForceCheck: true,
            checkingMove: false,
            onStart: onStartPreview,
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
            zoneBatchPreview: create(DnsZoneBatchPreviewSchema, {
              zone: "example.com",
              domains: ["solo.example.com"],
              certificates: ["*.example.com"],
              canAct: true,
            }),
          }}
        />,
        {},
      );
      const moveZoneBtn = screen.getByRole("button", { name: "Move zone example.com to Hetzner DNS" });
      expect(moveZoneBtn).toBeVisible();
      expect(moveZoneBtn).toBeEnabled();
      expect(
        screen.getByText(
          "Moves 1 domain (solo.example.com) and shared certificate *.example.com in example.com together.",
        ),
      ).toBeVisible();
      await user.click(moveZoneBtn);
      expect(onStartPreview).toHaveBeenCalledWith("hetzner", { zoneBatch: true });
      rPreview.unmount();

      // Non-admin with hidden wildcard certificate gets a disabled Move zone button,
      // install-admin wording (even across multiple visible domains, W6), and no cert leak.
      const rHiddenPreview = renderWithApi(
        <TrafficPathView
          path={previewPath}
          dnsMoveActions={{
            moveTargets: previewTargets,
            mayMoveDns: true,
            mayForceCheck: false,
            checkingMove: false,
            onStart: vi.fn(),
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
            zoneBatchPreview: create(DnsZoneBatchPreviewSchema, {
              zone: "example.com",
              domains: ["solo.example.com", "api.example.com"],
              hiddenCertificates: 1,
              canAct: false,
            }),
          }}
        />,
        {},
      );
      expect(screen.getByRole("button", { name: "Move zone example.com to Hetzner DNS" })).toBeDisabled();
      expect(
        screen.getByText("Moving example.com includes a shared certificate and needs an install admin."),
      ).toBeVisible();
      rHiddenPreview.unmount();

      // W6: hidden-only certificate on standalone move hold and active batch card
      // also asks for an install admin (not project access), and post-switch hold says "Move zone".
      const hiddenSoloPath = create(TrafficPathSchema, {
        domain: "solo.example.com",
        environmentId: "env_1",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "web-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          detailCode: DnsMoveDetailCode.BATCH_WILDCARD_REQUIRES_BATCH,
          hiddenSiblingCertificates: 1,
          canStartZoneBatch: false,
        },
      });
      const rHiddenSolo = renderWithApi(
        <TrafficPathView
          path={hiddenSoloPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            mayForceCheck: false,
            checkingMove: false,
            onStart: vi.fn(),
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
          }}
        />,
        {},
      );
      expect(
        screen.getByText(
          /1 shared certificate in example\.com is still on Cloudflare after example\.com switched to Hetzner\. Move zone example\.com or have an install admin update the certificate before finishing\./,
        ),
      ).toBeVisible();
      expect(
        screen.getByText("Ask an install admin to move the whole zone with its shared certificate."),
      ).toBeVisible();
      rHiddenSolo.unmount();

      const hiddenBatchPath = create(TrafficPathSchema, {
        domain: "app.example.com",
        environmentId: "env_1",
        entry: {
          provider: "cloudflare",
          providerKind: "cloudflare",
          zone: "example.com",
          ttl: 60,
          records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "web-1" }],
        },
        ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true }],
        dnsMove: {
          phase: DnsMovePhase.VERIFIED,
          fromProvider: "cloudflare",
          fromProviderKind: "cloudflare",
          fromZone: "example.com",
          toProvider: "hetzner",
          toProviderKind: "hetzner",
          toZone: "example.com",
          batch: {
            id: "dmb_hidden_cert",
            zone: "example.com",
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            phase: DnsMovePhase.VERIFIED,
            canAct: false,
            canFinish: false,
            members: [{ domain: "app.example.com", phase: DnsMovePhase.VERIFIED, canFinish: false }],
            hiddenCertificates: 1,
          },
        },
      });
      const rHiddenBatch = renderWithApi(
        <TrafficPathView
          path={hiddenBatchPath}
          dnsMoveActions={{
            moveTargets: [],
            mayMoveDns: true,
            mayForceCheck: false,
            checkingMove: false,
            onStart: vi.fn(),
            onPickTarget: vi.fn(),
            onCheckMove: vi.fn(),
            onCancel: vi.fn(),
            onFinish: vi.fn(),
          }}
        />,
        {},
      );
      expect(
        screen.getByText("This move includes a shared certificate. Ask an install admin to act on it."),
      ).toBeVisible();
      rHiddenBatch.unmount();
    });
  });
});

describe("DigitalOcean reserved IPv4", () => {
  const provider = "digitalocean";
  const ip = "203.0.113.10";
  const entry = { provider, addresses: [ip], holder: "srv_1", location: "fra1", pool: "web", floatingIp: true };
  const open = (
    cloudEntry?: Partial<typeof entry> & { needsReview?: boolean; stateReason?: string },
    occupied = false,
    missing = false,
  ) => {
    const planFleetEntry = vi.fn(() => ({
      change: create(ChangeSchema, { id: "chg_ip", state: ChangeState.PLANNED, plan: { fingerprint: "fp_ip" } }),
    }));
    const listCloudCatalog = vi.fn(() => ({
      checks: ["reserved_ip:read", "byoip_prefix:read"].map((scope, i) => ({
        scope,
        state: missing && i === 1 ? CloudCheck_State.LACKS : CloudCheck_State.HAS,
      })),
    }));
    const watchServers = async function* (req: unknown, ctx: HandlerContext) {
      for (const s of kept.ingress)
        yield changed(
          aServer({
            id: s.serverId,
            name: s.serverName,
            cloud: { provider, location: s.region === "eu" ? "fra1" : "nyc3" },
            labels: { pool: "web" },
          }),
        );
      yield snapshotComplete;
      yield* quietWatch(req, ctx);
    };
    const getTrafficPath = vi.fn(() => ({
      path: { ...kept, ...(cloudEntry ? { cloudEntry: { ...entry, ...cloudEntry } } : {}) },
    }));
    renderWithApi(
      <ChangeSheetProvider>
        <TrafficPathSheet domain={kept.domain} onClose={() => {}} />
      </ChangeSheetProvider>,
      {
        domains: { getTrafficPath },
        servers: {
          watchServers,
          listCloudCatalog,
          listCloudReview: () => ({
            account: { provider },
            entries: occupied ? [{ provider, location: "fra1", name: "prior.example.com" }] : [],
          }),
        },
        changes: { planFleetEntry },
        auth: { getAuthState: () => authState() },
        system: { getVersion: version },
      },
    );
    return { planFleetEntry, listCloudCatalog, getTrafficPath };
  };
  it("plans the eligible region and pool, with the listed price", async () => {
    const { planFleetEntry } = open();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Add a reserved IP" }));
    expect(screen.getByLabelText("Region")).toHaveValue("fra1");
    expect(screen.getByLabelText("Pool")).toHaveValue("web");
    expect(screen.getByText(/reserved IPv4 as free while assigned/)).toHaveTextContent("$5.00");
    await user.click(screen.getByRole("button", { name: "Review entry" }));
    await waitFor(() =>
      expect(planFleetEntry).toHaveBeenCalledWith(
        expect.objectContaining({ provider, domain: kept.domain, location: "fra1", pool: "web", floatingIp: true }),
        expect.anything(),
      ),
    );
  });
  it.each([
    [true, false],
    [false, true],
  ])("does not offer an occupied region or a token without room reads (%s, %s)", async (occupied, missing) => {
    const { listCloudCatalog } = open(undefined, occupied, missing);
    await waitFor(() => expect(listCloudCatalog).toHaveBeenCalled());
    expect(screen.queryByRole("button", { name: "Add a reserved IP" })).toBeNull();
  });
  it("offers the new owned holder only for a reviewed plan", async () => {
    const user = userEvent.setup();
    const { planFleetEntry } = open({ needsReview: true, holder: "srv_2" });
    await user.click(await screen.findByRole("button", { name: "Keep it on web-2" }));
    await waitFor(() =>
      expect(planFleetEntry).toHaveBeenCalledWith(
        expect.objectContaining({ provider, acceptHolder: "srv_2", remove: false }),
        expect.anything(),
      ),
    );
  });
  it("offers only release on an address Dockwell cannot write", async () => {
    const user = userEvent.setup();
    const { planFleetEntry } = open({ needsReview: true, holder: "" });
    await user.click(await screen.findByRole("button", { name: "Use servers' own records" }));
    expect(screen.queryByRole("radio", { name: "Delete the reserved IP" })).toBeNull();
    expect(screen.getByRole("radio", { name: "Keep it at DigitalOcean" })).toBeChecked();
    await user.click(screen.getByRole("button", { name: "Review entry removal" }));
    await waitFor(() =>
      expect(planFleetEntry).toHaveBeenCalledWith(
        expect.objectContaining({ provider, remove: true, keepAddress: true }),
        expect.anything(),
      ),
    );
  });
  it.each([
    [{}, `${ip} on web-1`],
    [{ stateReason: "moving" }, "Moving to web-1"],
    [{ holder: "" }, "Reaches no server"],
    [{ holder: "", stateReason: "unreadable" }, "Can't tell at DigitalOcean"],
  ] as const)("shows the current observation %j", async (value, words) => {
    open(value);
    expect(await screen.findByText((_, el) => el?.textContent === words && el.children.length <= 1)).toBeVisible();
  });
  it("opens Servers for a pending reserved IP and never guesses a state from English", async () => {
    open({ addresses: [], holder: "" });
    expect(await screen.findByRole("link", { name: "Review reserved IP setup on Servers" })).toHaveAttribute(
      "href",
      "/servers",
    );
  });
  it("offers a safe way out of an interrupted DNS cutover", async () => {
    open({ needsReview: true, stateReason: "cutover", holder: "" });
    expect(await screen.findByText(/stopped while switching DNS/)).toBeVisible();
    expect(screen.getByRole("button", { name: "Use servers' own records" })).toBeVisible();
    expect(screen.queryByRole("button", { name: /Keep it on/ })).toBeNull();
  });
  it("names the new holder and release in zh-CN", async () => {
    await activateLocale("zh-CN");
    try {
      open({ needsReview: true, holder: "srv_2" });
      expect(await screen.findByRole("button", { name: "保留在 web-2 上" })).toBeVisible();
      expect(screen.getByRole("button", { name: "使用服务器自己的记录" })).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });
});
