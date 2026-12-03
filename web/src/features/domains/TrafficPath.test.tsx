// SPDX-License-Identifier: AGPL-3.0-only

import { HealthState, TrafficBalancing, TrafficProblem } from "@dockwell/api";
import { screen, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";

// The sheet opens over a page, so its links stand in for the router's.
vi.mock("../../lib/links", () => ({
  RouterButtonLink: ({
    to,
    params,
    children,
  }: {
    to: string;
    params?: Record<string, string>;
    children?: ReactNode;
  }) => (
    <a href={Object.entries(params ?? {}).reduce((path, [key, value]) => path.replace(`$${key}`, value), to)}>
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

import { renderWithApi } from "../../test/render";
import { TrafficPathSheet } from "./TrafficPath";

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
    expect(within(dns).getByText("Hetzner entry needs cleanup")).toBeInTheDocument();
    expect(within(dns).getByText("A 192.0.2.1")).toBeInTheDocument();
    expect(within(dns).queryByText("Hetzner load balancer")).not.toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "Review entry removal" })).toBeInTheDocument();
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
    expect(within(replicas).getByText("2 of 3 healthy · 1 can't use its fleet address")).toBeInTheDocument();
    expect(within(replicas).getAllByText("50% of requests")).toHaveLength(2);
    expect(within(replicas).getByText("Update the agent on web-2 to check its replicas")).toBeInTheDocument();
    expect(within(replicas).getByText("Draining")).toBeInTheDocument();
    expect(screen.getByText("30 s before a replica stops")).toBeInTheDocument();
    expect(screen.getByText("Connects every 2 s")).toBeInTheDocument();
    expect(screen.getByText("The fewest connections, in the same region first")).toBeInTheDocument();
    expect(screen.queryByText("Each server sends to its own replicas")).not.toBeInTheDocument();
  });

  it("names each app above its replicas, opens each server, and offers the agent update an old ingress needs", async () => {
    const two = {
      ...kept,
      ingress: [
        ...kept.ingress,
        { serverId: "srv_4", serverName: "cache-1", healthy: false, problem: TrafficProblem.OLD_AGENT },
      ],
      routes: [...kept.routes, { path: "/api", service: "shop-api", environment: "production", project: "default" }],
      replicas: [
        ...kept.replicas,
        {
          service: "shop-api",
          serverId: "srv_1",
          serverName: "web-1",
          health: HealthState.HEALTHY,
          share: 0,
          reachable: true,
          fleetAddressProblem:
            "Fleet replica addresses need cgroup v2 and a dedicated agent cgroup. Enable cgroup v2 and restart the Dockwell service",
        },
      ],
    };
    renderWithApi(<TrafficPathSheet domain="app.example.com" onClose={() => {}} />, {
      domains: { getTrafficPath: () => ({ path: two }) },
    });
    const ingress = await screen.findByRole("listitem", { name: "Ingress" });
    expect(within(ingress).getByText("Its agent is too old to serve the domain")).toBeInTheDocument();
    expect(within(ingress).getByRole("link", { name: "Update its agent" })).toHaveAttribute(
      "href",
      "/servers/srv_4/updates",
    );
    expect(within(ingress).getByRole("link", { name: "cache-1" })).toHaveAttribute("href", "/servers/srv_4");

    const replicas = screen.getByRole("listitem", { name: "Replicas" });
    expect(within(replicas).getByText("3 of 4 healthy · 2 can't use their fleet addresses")).toBeInTheDocument();
    const shop = within(replicas).getByRole("region", { name: "shop" });
    expect(within(shop).getAllByRole("listitem")).toHaveLength(3);
    const api = within(replicas).getByRole("region", { name: "shop-api" });
    expect(within(api).getByRole("heading", { name: "shop-api" })).toBeInTheDocument();
    expect(within(api).getByRole("link", { name: "web-1" })).toHaveAttribute("href", "/servers/srv_1");
    expect(
      within(api)
        .getByText(/need cgroup v2/)
        .closest(".traffic-problem"),
    ).toHaveClass("dw-tone-warning");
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
});
