// SPDX-License-Identifier: AGPL-3.0-only

import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  Connection,
  FleetAddressReason,
  FleetRangeConflictKind,
  HealthState,
  Role,
  TrafficBalancing,
  TrafficProblem,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";

// The card sits on a server's page, so its links stand in for the router's, with their search.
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
import { type Api, renderWithApi, version } from "../../test/render";
import { aServer } from "../../test/servers";
import { FleetTraffic } from "./FleetTraffic";

const web2 = aServer({ id: "srv_2", name: "web-2" });

const shopPath = {
  domain: "shop.example.com",
  mesh: true,
  balancing: TrafficBalancing.LEAST_CONNECTIONS,
  probeSeconds: 2,
  drainSeconds: 30,
  ingress: [
    { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.6 },
    { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.4, problem: TrafficProblem.REMOTES_CLOSED },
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
      reachable: false,
      fleetAddressProblem: "The replica's fleet address has not answered",
    },
  ],
};

const blogPath = {
  domain: "blog.example.com",
  mesh: true,
  ingress: [
    { serverId: "srv_1", serverName: "web-1", healthy: true, share: 1 },
    { serverId: "srv_2", serverName: "web-2", healthy: false, problem: TrafficProblem.NOT_SERVING },
  ],
  routes: [{ path: "", service: "blog", serviceId: "svc_2", environment: "production", project: "default" }],
  replicas: [
    { service: "blog", serverId: "srv_1", serverName: "web-1", health: HealthState.HEALTHY, share: 1, reachable: true },
  ],
};

/** blog.example.com where web-2's agent is too old to serve it. */
const oldBlogPath = {
  ...blogPath,
  ingress: [
    { serverId: "srv_1", serverName: "web-1", healthy: true, share: 1 },
    { serverId: "srv_2", serverName: "web-2", healthy: false, problem: TrafficProblem.OLD_AGENT },
  ],
};

/** api.example.com, whose routes run on web-1 alone, with a replica of its app on web-2 too. */
const apiPath = {
  domain: "api.example.com",
  mesh: true,
  ingress: [{ serverId: "srv_1", serverName: "web-1", healthy: true, share: 1 }],
  routes: [{ path: "", service: "api", serviceId: "svc_3", environment: "production", project: "default" }],
  replicas: [
    {
      service: "api",
      serverId: "srv_1",
      serverName: "web-1",
      health: HealthState.HEALTHY,
      share: 0.7,
      reachable: true,
    },
    {
      service: "api",
      serverId: "srv_2",
      serverName: "web-2",
      health: HealthState.HEALTHY,
      share: 0.3,
      reachable: true,
    },
  ],
};

/** A fleet domain as ListDomains lists it, with the servers its routes run on and the app they reach. */
function fleetDomain(name: string, servers: string[], service = "") {
  return {
    name,
    fleet: true,
    environmentId: "env_1",
    routes: service ? [{ name: `${service}-www`, service }] : [],
    servers: servers.map((serverId) => ({ serverId })),
  };
}

const domains = [
  fleetDomain("blog.example.com", ["srv_1", "srv_2"], "blog"),
  { name: "one.example.com", servers: [{ serverId: "srv_2" }] },
  fleetDomain("shop.example.com", ["srv_1", "srv_2"], "shop"),
];

/** An app in env_1, deployed on these servers. */
function anAppOn(id: string, name: string, servers: string[]) {
  return { id, resource: { name, scope: "env_1" }, deployments: servers.map((serverId) => ({ serverId })) };
}

const paths: Record<string, unknown> = {
  "shop.example.com": shopPath,
  "blog.example.com": blogPath,
  "api.example.com": apiPath,
};

function open(
  api: Partial<NonNullable<Api["domains"]>> & { listServices?: () => unknown } = {},
  auth = authState(),
  server = web2,
) {
  const { listServices, ...domainsApi } = api;
  return renderWithApi(<FleetTraffic server={server} />, {
    domains: {
      listDomains: () => ({ domains }),
      getTrafficPath: (req) => ({ path: paths[req.domain] as typeof shopPath }),
      ...domainsApi,
    },
    services: listServices ? { listServices: listServices as never } : undefined,
    auth: { getAuthState: () => auth },
    system: { getVersion: version },
  });
}

/** A path read for each domain, counted by domain. */
function countedPaths(answer: (domain: string) => unknown = (domain) => paths[domain]) {
  const calls: Record<string, number> = {};
  const getTrafficPath = vi.fn((req: { domain: string }) => {
    calls[req.domain] = (calls[req.domain] ?? 0) + 1;
    const path = answer(req.domain);
    if (path instanceof Error) throw path;
    return { path: path as typeof shopPath };
  });
  return { calls, getTrafficPath };
}

const rowOf = (part: HTMLElement, name: string) =>
  within(part).getByRole("button", { name }).closest("li") as HTMLElement;

describe("a server's fleet traffic", () => {
  it("says of each fleet domain it's ingress for how this server stands, with Traffic path's states", async () => {
    open();
    const ingress = await screen.findByRole("region", { name: "Ingress" });
    expect(within(ingress).getByText("1 of 2 serving")).toBeInTheDocument();
    const shop = rowOf(ingress, "shop.example.com");
    expect(within(shop).getByText("40% of requests")).toBeInTheDocument();
    expect(within(shop).getByText("This server can't reach replicas on other servers")).toBeInTheDocument();
    const blog = rowOf(ingress, "blog.example.com");
    expect(within(blog).getByText("This server doesn't answer with this domain's certificate")).toBeInTheDocument();
    expect(blog).not.toHaveTextContent("of requests");
    // A domain served from one server isn't the fleet's.
    expect(screen.queryByText("one.example.com")).not.toBeInTheDocument();
  });

  it("shows the apps whose replicas here a fleet domain reaches, with health, share and problem", async () => {
    open();
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    expect(within(replicas).getByText("1 of 1 taking traffic · 1 needs attention")).toBeInTheDocument();
    expect(within(replicas).getByRole("link", { name: "shop" })).toHaveAttribute("href", "/apps/svc_1");
    expect(within(replicas).getByText(/^50% of/)).toHaveTextContent("50% of shop.example.com");
    expect(within(replicas).getByText("The replica's fleet address has not answered")).toBeInTheDocument();
    expect(within(replicas).getByText("Only this server reaches it")).toBeInTheDocument();
    // blog's replica is on web-1, not here.
    expect(within(replicas).queryByRole("link", { name: "blog" })).not.toBeInTheDocument();
  });

  it("shows one row for an app that two domains reach, with a share of each", async () => {
    const blogWithShop = {
      ...blogPath,
      routes: [
        ...blogPath.routes,
        { path: "/shop", service: "shop", serviceId: "svc_1", environment: "production", project: "default" },
      ],
      replicas: [
        ...blogPath.replicas,
        {
          service: "shop",
          serverId: "srv_2",
          serverName: "web-2",
          health: HealthState.HEALTHY,
          share: 0.25,
          reachable: true,
        },
      ],
    };
    open({
      getTrafficPath: (req) => ({
        path: (req.domain === "blog.example.com" ? blogWithShop : shopPath) as typeof shopPath,
      }),
    });
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText(/^25% of/);
    expect(within(replicas).getAllByRole("link", { name: "shop" })).toHaveLength(1);
    const shop = within(replicas).getByRole("link", { name: "shop" }).closest("li") as HTMLElement;
    expect(within(shop).getByText(/^50% of/)).toHaveTextContent("50% of shop.example.com");
    expect(within(shop).getByText(/^25% of/)).toHaveTextContent("25% of blog.example.com");
    expect(within(replicas).getByText("1 of 1 taking traffic · 1 needs attention")).toBeInTheDocument();
  });

  it("shows a replica that takes no share with its domain and no percentage", async () => {
    const draining = {
      ...shopPath,
      replicas: [{ ...shopPath.replicas[1], draining: true, reachable: true, fleetAddressProblem: "" }],
    };
    const down = {
      ...apiPath,
      replicas: [{ ...apiPath.replicas[1], health: HealthState.UNHEALTHY }],
    };
    open({
      listDomains: () => ({ domains: [...domains, fleetDomain("api.example.com", ["srv_1"], "api")] }),
      listServices: () => ({ services: [anAppOn("svc_3", "api", ["srv_1", "srv_2"])] }),
      getTrafficPath: (req) => ({
        path: (req.domain === "shop.example.com"
          ? draining
          : req.domain === "api.example.com"
            ? down
            : blogPath) as typeof shopPath,
      }),
    });
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    const shop = (await within(replicas).findByRole("link", { name: "shop" })).closest("li") as HTMLElement;
    expect(within(shop).getByRole("button", { name: "shop.example.com" })).toBeInTheDocument();
    expect(within(shop).getByText("Draining")).toBeInTheDocument();
    expect(shop).not.toHaveTextContent("%");
    const api = (await within(replicas).findByRole("link", { name: "api" })).closest("li") as HTMLElement;
    expect(within(api).getByRole("button", { name: "api.example.com" })).toBeInTheDocument();
    expect(within(api).getByText("Held out · failing health check")).toBeInTheDocument();
    expect(api.querySelector(".dw-status")).toHaveClass("dw-tone-warning");
    expect(api).not.toHaveTextContent("%");
    expect(api).not.toHaveTextContent("Only this server reaches it");
    // Taking no share, its name and domain keep to one line on a phone, its reason under them (#1049, G7).
    expect(shop).toHaveClass("is-idle");
    expect(api).toHaveClass("is-idle");
    expect(within(replicas).getByText("0 of 2 taking traffic")).toBeInTheDocument();
  });

  it("shows shared Down and Waiting states on replica rows instead of stopped/unknown or Only this server reaches it (F9)", async () => {
    const downServer = aServer({
      id: "srv_2",
      name: "web-2",
      connection: Connection.UNREACHABLE,
      lastSeenTime: timestampFromDate(new Date(Date.now() - 4 * 60_000)),
    });
    const downPath = {
      ...shopPath,
      ingress: [
        shopPath.ingress[0],
        { serverId: "srv_2", serverName: "web-2", healthy: false, problem: TrafficProblem.OFFLINE },
      ],
      replicas: [
        shopPath.replicas[0],
        {
          service: "shop",
          serverId: "srv_2",
          serverName: "web-2",
          health: HealthState.NOT_RUNNING,
          share: 0,
          reachable: false,
        },
      ],
    };
    const { unmount } = open(
      {
        getTrafficPath: (req) => ({
          path: (req.domain === "shop.example.com" ? downPath : blogPath) as typeof shopPath,
        }),
      },
      authState(),
      downServer,
    );
    const replicasDown = await screen.findByRole("region", { name: "Replicas" });
    const shopDown = (await within(replicasDown).findByRole("link", { name: "shop" })).closest("li") as HTMLElement;
    expect(shopDown.querySelector(".dw-status")).toHaveClass("dw-tone-critical");
    expect(within(shopDown).getByText(/Down · Last heard/)).toBeInTheDocument();
    expect(shopDown).not.toHaveTextContent("Only this server reaches it");
    expect(within(replicasDown).getByText("0 of 1 taking traffic")).toBeInTheDocument();
    unmount();

    const waitingServer = aServer({ id: "srv_2", name: "web-2", connection: Connection.PENDING });
    const waitingPath = {
      ...shopPath,
      ingress: [
        shopPath.ingress[0],
        { serverId: "srv_2", serverName: "web-2", healthy: false, problem: TrafficProblem.WAITING_AGENT },
      ],
      replicas: [
        shopPath.replicas[0],
        {
          service: "shop",
          serverId: "srv_2",
          serverName: "web-2",
          health: HealthState.UNKNOWN,
          share: 0,
          reachable: false,
        },
      ],
    };
    open(
      {
        getTrafficPath: (req) => ({
          path: (req.domain === "shop.example.com" ? waitingPath : blogPath) as typeof shopPath,
        }),
      },
      authState(),
      waitingServer,
    );
    const replicasWait = await screen.findByRole("region", { name: "Replicas" });
    const shopWait = (await within(replicasWait).findByRole("link", { name: "shop" })).closest("li") as HTMLElement;
    expect(shopWait.querySelector(".dw-status")).toHaveClass("dw-tone-idle");
    expect(within(shopWait).getByText("Waiting for its agent")).toBeInTheDocument();
    expect(shopWait).not.toHaveTextContent("Only this server reaches it");
  });

  it("uses 代理 consistently in zh-CN for outdated agent ingress warnings (F11)", async () => {
    await activateLocale("zh-CN");
    try {
      open({
        getTrafficPath: (req) => ({
          path: (req.domain === "blog.example.com" ? oldBlogPath : shopPath) as typeof shopPath,
        }),
      });
      const ingress = await screen.findByRole("region", { name: "入口" });
      expect(await within(ingress).findByText("这台服务器的代理已过时，因此不提供这个域名")).toBeInTheDocument();
    } finally {
      await activateLocale("en");
    }
  });

  it("says where each of two apps with one name is, and nothing where a name is its own", async () => {
    const twoWebs = {
      ...shopPath,
      routes: [
        { path: "", service: "web", serviceId: "svc_a", environment: "production", project: "default" },
        { path: "/b", service: "shop", serviceId: "svc_1", environment: "production", project: "default" },
      ],
      replicas: [
        {
          service: "web",
          serverId: "srv_2",
          serverName: "web-2",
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
        },
      ],
    };
    const otherWeb = {
      ...blogPath,
      routes: [{ path: "", service: "web", serviceId: "svc_b", environment: "staging", project: "tools" }],
      replicas: [
        {
          service: "web",
          serverId: "srv_2",
          serverName: "web-2",
          health: HealthState.HEALTHY,
          share: 1,
          reachable: true,
        },
      ],
    };
    open({
      getTrafficPath: (req) => ({ path: (req.domain === "shop.example.com" ? twoWebs : otherWeb) as typeof shopPath }),
    });
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await waitFor(() => expect(within(replicas).getAllByRole("link", { name: "web" })).toHaveLength(2));
    expect(within(replicas).getByText("default / production")).toBeInTheDocument();
    expect(within(replicas).getByText("tools / staging")).toBeInTheDocument();
    const shop = within(replicas).getByRole("link", { name: "shop" }).closest("li") as HTMLElement;
    expect(shop).not.toHaveTextContent("/ production");
  });

  it("opens a domain's traffic path from its name", async () => {
    const user = userEvent.setup();
    open();
    const ingress = await screen.findByRole("region", { name: "Ingress" });
    await user.click(within(ingress).getByRole("button", { name: "shop.example.com" }));
    const sheet = await screen.findByRole("dialog", { name: /Traffic path/ });
    expect(await within(sheet).findByRole("listitem", { name: "Route" })).toBeInTheDocument();
  });

  it("says where its agent is why it doesn't serve a domain, and leaves Upgrade agent to the page's header", async () => {
    open({
      getTrafficPath: (req) => ({
        path: (req.domain === "blog.example.com" ? oldBlogPath : shopPath) as typeof shopPath,
      }),
    });
    const ingress = await screen.findByRole("region", { name: "Ingress" });
    expect(
      await within(ingress).findByText("This server's agent is outdated, so it doesn't serve this domain"),
    ).toBeInTheDocument();
    // The server's page has Upgrade agent in its header and Agent card, so the card has none (#1049's review, L1).
    expect(screen.queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
  });

  it("says once that this server's agent is too old", async () => {
    // Two apps here, each told its agent is too old, from two domains.
    const one = {
      ...shopPath.replicas[1],
      reachable: true,
      fleetAddressProblem: "Update the agent on web-2 to check its replicas",
      agentOutdated: true,
    };
    const outdated = {
      ...shopPath,
      ingress: [shopPath.ingress[0], { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.4 }],
      routes: [
        ...shopPath.routes,
        { path: "/api", service: "shop-api", environment: "production", project: "default" },
      ],
      replicas: [one, { ...one, service: "shop-api" }],
    };
    open({
      getTrafficPath: (req) => ({ path: (req.domain === "shop.example.com" ? outdated : blogPath) as typeof shopPath }),
    });
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    expect(await screen.findAllByText("This server's agent is too old to check its replicas")).toHaveLength(1);
    // The rows say nothing of it, but count it.
    expect(replicas).not.toHaveTextContent("too old");
    expect(within(replicas).getByText("2 of 2 taking traffic · 2 need attention")).toBeInTheDocument();
    expect(screen.queryByText("Update the agent on web-2 to check its replicas")).not.toBeInTheDocument();
    // Upgrade agent is the page's, in its header and Agent card (#1049's review, L1).
    expect(screen.queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
  });

  it("offers no update to someone who can't open a server's updates, and says what fixes it", async () => {
    const outdated = {
      ...shopPath,
      replicas: [
        {
          ...shopPath.replicas[1],
          fleetAddressProblem: "Update the agent on web-2 to check its replicas",
          agentOutdated: true,
        },
      ],
    };
    open(
      {
        getTrafficPath: (req) => ({
          path: (req.domain === "blog.example.com" ? oldBlogPath : outdated) as typeof shopPath,
        }),
      },
      authState({ user: { ...mira, role: Role.VIEWER } }),
    );
    await screen.findByText("This server's agent is outdated, so it doesn't serve this domain");
    expect(
      await screen.findByText("This server's agent is too old to check its replicas. Updating it fixes this"),
    ).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
  });

  // Each code has the panel's own words, as Traffic path has them (#1039). The row's name opens
  // the app and the card's own button updates the agent, so the docs are the one link a row adds.
  describe("words each fleet address problem by its code", () => {
    const docs = "https://github.com/Dockwell/dockwell/blob/main/docs/fleet.md";
    const withReason = (path: typeof shopPath, reason: FleetAddressReason) => ({
      ...path,
      replicas: [{ ...shopPath.replicas[1], fleetAddressProblem: "What the agent said", fleetAddressReason: reason }],
    });
    const notesOf = async () => {
      const replicas = await screen.findByRole("region", { name: "Replicas" });
      return within(replicas).getByRole("link", { name: "shop" }).closest("li") as HTMLElement;
    };

    it("says a problem of this server's own once, on the card, with its docs", async () => {
      // shop and shop-api both run here, and blog.example.com reaches shop too: each says web-2 runs cgroup v1.
      const twoApps = (path: typeof shopPath) => {
        const one = withReason(path, FleetAddressReason.CGROUP_V1).replicas[0];
        return {
          ...path,
          routes: [
            ...path.routes,
            { path: "/api", service: "shop-api", environment: "production", project: "default" },
          ],
          replicas: [one, { ...one, service: "shop-api" }],
        };
      };
      open({
        getTrafficPath: (req) => ({
          path: (req.domain === "shop.example.com"
            ? twoApps(shopPath)
            : { ...twoApps(shopPath), domain: "blog.example.com" }) as typeof shopPath,
        }),
      });
      const replicas = await screen.findByRole("region", { name: "Replicas" });
      await waitFor(() => expect(within(replicas).getAllByText(/^\d+% of/)).toHaveLength(4));
      expect(
        screen.getAllByText("This server runs cgroup v1, so its replicas are reached by their Docker addresses"),
      ).toHaveLength(1);
      expect(screen.getAllByRole("link", { name: "How to enable cgroup v2" })).toHaveLength(1);
      expect(screen.getByRole("link", { name: "How to enable cgroup v2" })).toHaveAttribute(
        "href",
        `${docs}#enable-cgroup-v2`,
      );
      // The rows say nothing of it, but count it.
      expect(within(replicas).queryByText(/cgroup v1|What the agent said/)).not.toBeInTheDocument();
      expect(within(replicas).getByText("2 of 2 taking traffic · 2 need attention")).toBeInTheDocument();
    });

    it.each([
      {
        reason: FleetAddressReason.NO_AGENT_CGROUP,
        words: "This server's agent shares its cgroup, so its replicas are reached by their Docker addresses",
        link: "How to give the agent its own cgroup",
        wide: true,
      },
      {
        reason: FleetAddressReason.SOCKET_MATCHING,
        words:
          "This server's kernel can't match sockets by cgroup, so its replicas are reached by their Docker addresses",
        link: "How to enable socket matching",
        wide: true,
      },
      {
        reason: FleetAddressReason.NETWORK_PRIVILEGES,
        words: "This server's agent lacks the network privileges to set up fleet addresses",
        link: "How to give it network privileges",
        wide: true,
      },
      {
        reason: FleetAddressReason.FENCE_UNVERIFIED,
        words: "The server can't verify the drain fence, so the drain waits",
        link: "How to check the drain fence",
      },
      {
        reason: FleetAddressReason.NOT_ANSWERING,
        words: "Its fleet address doesn't answer. Make the app listen on every address, not only its Docker one",
      },
      {
        reason: FleetAddressReason.DOCKER_ADDRESS_HELD,
        words: "An ingress still reaches this replica by its Docker address while it moves to its fleet address",
      },
      {
        reason: FleetAddressReason.ENDPOINTS_CHANGED,
        words: "Its Docker endpoints changed during the drain. The drain goes on once the fence catches up",
      },
      { reason: 99 as FleetAddressReason, words: "What the agent said" },
      { reason: FleetAddressReason.UNSPECIFIED, words: "What the agent said" },
      // Words the agent starts lowercase, as an older agent's range conflict, start a line with a capital.
      {
        reason: FleetAddressReason.UNSPECIFIED,
        problem: "fleet range 10.233.255.192/26 conflicts with Docker network shop",
        words: "Fleet range 10.233.255.192/26 conflicts with Docker network shop",
      },
    ])("code $reason: $words", async ({ reason, problem, words, link, wide }) => {
      const coded = withReason(shopPath, reason);
      const path = problem
        ? { ...coded, replicas: coded.replicas.map((r) => ({ ...r, fleetAddressProblem: problem })) }
        : coded;
      open({
        getTrafficPath: (req) => ({
          path: (req.domain === "shop.example.com" ? path : blogPath) as typeof shopPath,
        }),
      });
      const row = await notesOf();
      // This server's own problem is the card's, once; the replica's own is its row's.
      const holder = wide ? (row.closest(".fleet-traffic") as HTMLElement) : row;
      expect(await within(holder).findByText(words)).toBeInTheDocument();
      if (wide) {
        expect(within(row).queryByText(words)).not.toBeInTheDocument();
        expect(within(holder).getByRole("link", { name: link })).toBeInTheDocument();
      }
      const links = within(row)
        .getAllByRole("link")
        .map((a) => a.textContent);
      // The app's name is the way to it, so no row says Open app.
      expect(links).toEqual(link && !wide ? ["shop", link] : ["shop"]);
      expect(screen.queryByRole("link", { name: "Upgrade agent" })).not.toBeInTheDocument();
    });

    // A replica on no Docker bridge keeps its way forward on the card: its environment's Compose
    // file for who may change it, else the docs (#1060's re-check, N5).
    describe("a replica on no Docker bridge", () => {
      const onNoBridge = {
        ...shopPath,
        replicas: [
          {
            ...shopPath.replicas[1],
            fleetAddressProblem: "the fleet replica has no suitable Docker bridge",
            fleetAddressReason: FleetAddressReason.NO_BRIDGE,
            replicaNetworks: [{ name: "lan", driver: "macvlan" }],
            environmentId: "env_01SHOP",
          },
        ],
      };
      const renderNoBridge = (auth = authState()) =>
        open(
          {
            getTrafficPath: (req) => ({
              path: (req.domain === "shop.example.com" ? onNoBridge : blogPath) as typeof shopPath,
            }),
          },
          auth,
        );

      it("opens the Compose file for an admin", async () => {
        renderNoBridge();
        const row = await notesOf();
        expect(
          await within(row).findByText(
            "It's on no Docker bridge, only lan (macvlan), so it's reached by its Docker address",
          ),
        ).toBeInTheDocument();
        expect(within(row).getByRole("link", { name: "Open Compose file" })).toHaveAttribute(
          "href",
          "/servers/srv_2/docker/composes/env_01SHOP?view=file",
        );
      });

      it("leaves the app's name as the way to it for someone who can't change the file", async () => {
        renderNoBridge(authState({ user: { ...mira, role: Role.DEVELOPER } }));
        const row = await notesOf();
        expect(await within(row).findByText(/It's on no Docker bridge/)).toBeInTheDocument();
        expect(within(row).queryByRole("link", { name: "Open Compose file" })).not.toBeInTheDocument();
        // The row's name opens the app, as Open app does on Traffic path.
        expect(
          within(row)
            .getAllByRole("link")
            .map((a) => a.textContent),
        ).toEqual(["shop"]);
      });
    });

    // A fleet range conflict holds for every replica here: the card says it once, naming the
    // range and what conflicts, with what fixes it (#1041).
    describe("a fleet range conflict", () => {
      const network = "4f1c9a8b7e6d5c4b3a2918f7e6d5c4b3a2918f7e6d5c4b3a2918f7e6d5c4b3a";
      const conflicted = (rangeConflict: object) => {
        const one = {
          ...shopPath.replicas[1],
          fleetAddressProblem: "fleet range 10.233.255.192/26 conflicts with Docker network shop",
          fleetAddressReason: FleetAddressReason.RANGE_CONFLICT,
          rangeConflict: { range: "10.233.255.192/26", ...rangeConflict },
        };
        return {
          ...shopPath,
          routes: [
            ...shopPath.routes,
            { path: "/api", service: "shop-api", environment: "production", project: "default" },
          ],
          replicas: [one, { ...one, service: "shop-api" }],
        } as unknown as typeof shopPath;
      };
      const openWith = (rangeConflict: object, auth = authState()) => {
        const path = conflicted(rangeConflict);
        open(
          {
            getTrafficPath: (req) => ({
              path:
                req.domain === "shop.example.com" ? path : ({ ...path, domain: "blog.example.com" } as typeof shopPath),
            }),
          },
          auth,
        );
      };

      const then = ", so its replicas are reached by their Docker addresses";

      it("says a Docker network once, with Open network", async () => {
        openWith({ kind: FleetRangeConflictKind.DOCKER_NETWORK, name: "shop", networkId: network });
        const replicas = await screen.findByRole("region", { name: "Replicas" });
        await waitFor(() => expect(within(replicas).getAllByText(/^\d+% of/)).toHaveLength(4));
        expect(
          screen.getAllByText(`This server's fleet range 10.233.255.192/26 conflicts with Docker network shop${then}`),
        ).toHaveLength(1);
        expect(screen.getAllByRole("link", { name: "Open network" })).toHaveLength(1);
        expect(screen.getByRole("link", { name: "Open network" })).toHaveAttribute(
          "href",
          `/servers/srv_2/docker/networks/${network}`,
        );
        expect(screen.queryByRole("button", { name: "Copy the command" })).not.toBeInTheDocument();
        // The rows say nothing of it, but count it.
        expect(within(replicas).queryByText(/fleet range/)).not.toBeInTheDocument();
        expect(within(replicas).getByText("2 of 2 taking traffic · 2 need attention")).toBeInTheDocument();
      });

      it.each([
        {
          kind: FleetRangeConflictKind.ROUTE,
          name: "10.233.255.0/24",
          table: 100,
          words: `This server's fleet range 10.233.255.192/26 conflicts with the route to 10.233.255.0/24${then}`,
          command: "sudo ip route del 10.233.255.0/24 table 100",
        },
        {
          kind: FleetRangeConflictKind.RULE,
          name: "100",
          table: 100,
          words: `This server's fleet range 10.233.255.192/26 conflicts with the policy rule at priority 100${then}`,
          command: "sudo ip rule del priority 100",
        },
        {
          kind: FleetRangeConflictKind.FLEET_TABLE_ROUTE,
          name: "10.233.255.200/32",
          table: 24629,
          words: `This server's fleet range 10.233.255.192/26 conflicts with a route Dockwell didn't add to its fleet routing table${then}`,
          command: "sudo ip route del 10.233.255.200/32 table 24629",
        },
      ])("says kind $kind once, with its command and its docs", async ({ kind, name, table, words, command }) => {
        const writeText = vi.fn(async () => {});
        Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
        openWith({ kind, name, table });
        expect(await screen.findByText(words)).toBeInTheDocument();
        expect(screen.getAllByText(words)).toHaveLength(1);
        const copy = screen.getAllByRole("button", { name: "Copy the command" });
        expect(copy).toHaveLength(1);
        await userEvent.click(copy[0] as HTMLElement);
        expect(writeText).toHaveBeenCalledWith(command);
        expect(screen.getByRole("link", { name: "How to clear the conflict" })).toHaveAttribute(
          "href",
          `${docs}#move-what-conflicts-with-the-fleet-range`,
        );
        expect(screen.queryByRole("link", { name: "Open network" })).not.toBeInTheDocument();
      });

      it.each([
        { kind: FleetRangeConflictKind.DOCKER_NETWORK, name: "shop", networkId: network },
        { kind: FleetRangeConflictKind.ROUTE, name: "10.233.255.0/24", table: 254 },
      ])("gives someone who can't change the server, for kind $kind, the docs an admin follows", async (conflict) => {
        openWith(conflict, authState({ user: { ...mira, role: Role.DEVELOPER } }));
        expect(
          await screen.findByText(/^This server's fleet range 10\.233\.255\.192\/26 conflicts with /),
        ).toBeVisible();
        expect(screen.queryByRole("link", { name: "Open network" })).not.toBeInTheDocument();
        expect(screen.queryByRole("button", { name: "Copy the command" })).not.toBeInTheDocument();
        expect(screen.getByRole("link", { name: "How an admin clears it" })).toBeInTheDocument();
      });

      it("says it in zh-CN", async () => {
        await activateLocale("zh-CN");
        try {
          openWith({ kind: FleetRangeConflictKind.DOCKER_NETWORK, name: "shop", networkId: network });
          expect(
            await screen.findByText(
              "这台服务器的集群地址段 10.233.255.192/26 与 Docker 网络 shop 冲突，因此通过 Docker 地址访问它的副本",
            ),
          ).toBeVisible();
          expect(screen.getByRole("link", { name: "打开网络" })).toBeInTheDocument();
        } finally {
          await activateLocale("en");
        }
      });

      it("says a route in zh-CN, with its command and its docs", async () => {
        await activateLocale("zh-CN");
        try {
          openWith({ kind: FleetRangeConflictKind.ROUTE, name: "10.233.255.0/24", table: 254 });
          expect(
            await screen.findByText(
              "这台服务器的集群地址段 10.233.255.192/26 与通往 10.233.255.0/24 的路由冲突，因此通过 Docker 地址访问它的副本",
            ),
          ).toBeVisible();
          expect(screen.getByRole("button", { name: "复制命令" })).toBeVisible();
          expect(screen.getByRole("link", { name: "如何解决冲突" })).toBeInTheDocument();
        } finally {
          await activateLocale("en");
        }
      });
    });
  });

  it("reads no path, and shows nothing, for a server with nothing in the fleet", async () => {
    const listDomains = vi.fn(() => ({ domains }));
    const listServices = vi.fn(() => ({ services: [anAppOn("svc_1", "shop", ["srv_1", "srv_2"])] }));
    const { getTrafficPath } = countedPaths();
    const { container } = open(
      { listDomains, listServices, getTrafficPath },
      authState(),
      aServer({ id: "srv_9", name: "db-1" }),
    );
    await waitFor(() => expect(listDomains).toHaveBeenCalled());
    await waitFor(() => expect(listServices).toHaveBeenCalled());
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(getTrafficPath).not.toHaveBeenCalled();
    expect(container).toBeEmptyDOMElement();
  });

  it("reads the path of a domain whose app has a replica here, though its routes run elsewhere", async () => {
    const { calls, getTrafficPath } = countedPaths();
    open({
      listDomains: () => ({
        domains: [
          ...domains,
          fleetDomain("api.example.com", ["srv_1"], "api"),
          fleetDomain("docs.example.com", ["srv_1"], "docs"),
        ],
      }),
      listServices: () => ({
        services: [anAppOn("svc_3", "api", ["srv_1", "srv_2"]), anAppOn("svc_4", "docs", ["srv_1"])],
      }),
      getTrafficPath,
    });
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    expect(await within(replicas).findByRole("link", { name: "api" })).toHaveAttribute("href", "/apps/svc_3");
    expect(within(replicas).getByText(/^30% of/)).toHaveTextContent("30% of api.example.com");
    // web-2 isn't api.example.com's ingress, so it isn't listed there.
    expect(
      within(screen.getByRole("region", { name: "Ingress" })).queryByText("api.example.com"),
    ).not.toBeInTheDocument();
    // docs runs on web-1 alone: nothing of it is here, so its path isn't read.
    expect(calls["docs.example.com"]).toBeUndefined();
  });

  it("shows nothing, and asks for no path, where there's no fleet domain", async () => {
    const getTrafficPath = vi.fn(() => ({ path: shopPath }));
    const listDomains = vi.fn(() => ({ domains: [{ name: "one.example.com", servers: [{ serverId: "srv_2" }] }] }));
    const { container } = open({ listDomains, getTrafficPath });
    await waitFor(() => expect(listDomains).toHaveBeenCalled());
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(container).toBeEmptyDOMElement();
    expect(getTrafficPath).not.toHaveBeenCalled();
  });

  it("holds each row's place while its path is read, and counts nothing yet", async () => {
    open({
      getTrafficPath: (req) => (req.domain === "blog.example.com" ? new Promise(() => {}) : { path: shopPath }),
    });
    const ingress = await screen.findByRole("region", { name: "Ingress" });
    await within(ingress).findByText("40% of requests");
    expect(within(ingress).getByRole("button", { name: "blog.example.com" })).toBeInTheDocument();
    expect(within(ingress).getByRole("list")).toHaveAttribute("aria-busy", "true");
    expect(within(ingress).queryByText(/serving$/)).not.toBeInTheDocument();
    expect(await screen.findByText("Reading the fleet's traffic")).toBeInTheDocument();
  });

  it("says which domain's path it can't read, counts it as unknown, and reads it again", async () => {
    const user = userEvent.setup();
    let fail = true;
    open({
      getTrafficPath: (req) => {
        if (req.domain === "blog.example.com" && fail) throw new ConnectError("no", Code.Unavailable);
        return { path: paths[req.domain] as typeof shopPath };
      },
    });
    const ingress = await screen.findByRole("region", { name: "Ingress" });
    const blog = (await within(ingress).findByText("Can't read this domain's traffic path now")).closest(
      "li",
    ) as HTMLElement;
    expect(within(blog).getByRole("button", { name: "blog.example.com" })).toBeInTheDocument();
    // What isn't known isn't counted as not serving.
    expect(within(ingress).getByText("1 of 1 serving")).toBeInTheDocument();
    fail = false;
    await user.click(within(blog).getByRole("button", { name: "Try again" }));
    expect(
      await within(ingress).findByText("This server doesn't answer with this domain's certificate"),
    ).toBeInTheDocument();
    expect(within(ingress).getByText("1 of 2 serving")).toBeInTheDocument();
    expect(within(ingress).queryByText("Can't read this domain's traffic path now")).not.toBeInTheDocument();
  });

  it("keeps what a path said last when it can't be read again, and says so", async () => {
    const user = userEvent.setup();
    let fail = false;
    open({
      getTrafficPath: (req) => {
        if (req.domain === "shop.example.com" && fail) throw new ConnectError("no", Code.FailedPrecondition);
        return { path: paths[req.domain] as typeof shopPath };
      },
    });
    const ingress = await screen.findByRole("region", { name: "Ingress" });
    await within(ingress).findByText("40% of requests");
    fail = true;
    // The sheet reads the same path again as it opens, which fails now.
    await user.click(within(ingress).getByRole("button", { name: "shop.example.com" }));
    await user.click(await screen.findByRole("button", { name: "Close" }));
    const shop = rowOf(ingress, "shop.example.com");
    expect(
      await within(shop).findByText("Can't read this domain's traffic path now, so this is what it said last"),
    ).toBeInTheDocument();
    expect(within(shop).getByText("This server can't reach replicas on other servers")).toBeInTheDocument();
    expect(within(shop).getByRole("button", { name: "Try again" })).toBeInTheDocument();
  });

  it("counts the domains with replicas here whose paths it can't read, and reads only those again", async () => {
    const user = userEvent.setup();
    let fail = true;
    const { calls, getTrafficPath } = countedPaths((domain) =>
      domain === "api.example.com" && fail ? new ConnectError("no", Code.Unavailable) : paths[domain],
    );
    open({
      listDomains: () => ({ domains: [...domains, fleetDomain("api.example.com", ["srv_1"], "api")] }),
      listServices: () => ({ services: [anAppOn("svc_3", "api", ["srv_1", "srv_2"])] }),
      getTrafficPath,
    });
    const foot = (await screen.findByText("Can't read the traffic path of 1 more fleet domain with replicas here"))
      .parentElement as HTMLElement;
    const before = { ...calls };
    fail = false;
    await user.click(within(foot).getByRole("button", { name: "Try again" }));
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    expect(await within(replicas).findByRole("link", { name: "api" })).toBeInTheDocument();
    expect(calls["api.example.com"]).toBe((before["api.example.com"] ?? 0) + 1);
    expect(calls["shop.example.com"]).toBe(before["shop.example.com"]);
    expect(calls["blog.example.com"]).toBe(before["blog.example.com"]);
    expect(screen.queryByText(/more fleet domain/)).not.toBeInTheDocument();
  });

  it("hides stale shares and counts taking traffic via replicaCanTakeTraffic on blocked or unreachable domains (P1, #1106)", async () => {
    // Case A: healthy replica on web-2 is NOT taking traffic on api.example.com (remote ingress web-1 on REMOTES_CLOSED)
    // even with a stale sampled share (35%), so count is 0 of 1 taking traffic and no percentage shows.
    const blockedApi = {
      ...apiPath,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 1, problem: TrafficProblem.REMOTES_CLOSED },
      ],
      replicas: [
        apiPath.replicas[0],
        {
          service: "api",
          serverId: "srv_2",
          serverName: "web-2",
          health: HealthState.HEALTHY,
          share: 0.35,
          reachable: true,
        },
      ],
    };
    const { unmount } = open({
      listDomains: () => ({ domains: [fleetDomain("api.example.com", ["srv_1"], "api")] }),
      listServices: () => ({ services: [anAppOn("svc_3", "api", ["srv_1", "srv_2"])] }),
      getTrafficPath: () => ({ path: blockedApi as typeof shopPath }),
    });
    const replicasBlocked = await screen.findByRole("region", { name: "Replicas" });
    const apiRow = (await within(replicasBlocked).findByRole("link", { name: "api" })).closest("li") as HTMLElement;
    expect(within(replicasBlocked).getByText("0 of 1 taking traffic")).toBeInTheDocument();
    expect(apiRow).toHaveClass("is-idle");
    expect(apiRow).not.toHaveTextContent("35%");
    expect(within(apiRow).getByText("Not taking traffic · No ingress server can reach it")).toBeInTheDocument();
    unmount();

    // Case B: shop replica takes traffic on shop.example.com (local ingress web-2) but NOT on blocked.example.com
    // (remote ingress web-1 on REMOTES_CLOSED with stale 35% share): shows 50% of shop.example.com and
    // "Not taking traffic from blocked.example.com · No ingress server can reach it" with no stale 35%.
    const blockedShop = {
      domain: "blocked.example.com",
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 1, problem: TrafficProblem.REMOTES_CLOSED },
      ],
      routes: [{ path: "", service: "shop", serviceId: "svc_1", environment: "production", project: "default" }],
      replicas: [
        {
          service: "shop",
          serverId: "srv_2",
          serverName: "web-2",
          health: HealthState.HEALTHY,
          share: 0.35,
          reachable: true,
        },
      ],
    };
    open({
      listDomains: () => ({
        domains: [
          fleetDomain("shop.example.com", ["srv_1", "srv_2"], "shop"),
          fleetDomain("blocked.example.com", ["srv_1"], "shop"),
        ],
      }),
      listServices: () => ({ services: [anAppOn("svc_1", "shop", ["srv_1", "srv_2"])] }),
      getTrafficPath: (req) => ({
        path: (req.domain === "blocked.example.com" ? blockedShop : shopPath) as typeof shopPath,
      }),
    });
    const replicasMixed = await screen.findByRole("region", { name: "Replicas" });
    await within(replicasMixed).findByText(/^50% of/);
    const shopRow = within(replicasMixed).getByRole("link", { name: "shop" }).closest("li") as HTMLElement;
    expect(within(replicasMixed).getByText("1 of 1 taking traffic · 1 needs attention")).toBeInTheDocument();
    expect(shopRow).toHaveTextContent(/50% of shop\.example\.com/);
    expect(shopRow).not.toHaveTextContent("35%");
    expect(shopRow).toHaveTextContent(/Not taking traffic from blocked\.example\.com · No ingress server can reach it/);
  });
});
