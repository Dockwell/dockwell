// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  CertificateSchema,
  CertificateState,
  ChangeSchema,
  ChangeState,
  Connection,
  DomainSchema,
  DomainServerSchema,
  DomainStatusSchema,
  FleetAddressReason,
  FleetRangeConflictKind,
  HealthState,
  PlanAction,
  TrafficPathSchema,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { anApp, places, SERVER } from "../../test/apps";
import { type Api, feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

afterEach(() => {
  vi.useRealTimers();
});

const NOW = new Date(2026, 10, 4, 12, 0);

const issued = create(CertificateSchema, {
  state: CertificateState.ISSUED,
  expireTime: timestampFromDate(new Date(2027, 1, 1)),
});

const web = anApp("web", "nginx:1.27");

function fleetDomain(name = "shop.example.com") {
  return create(DomainSchema, {
    name,
    environmentId: "env_prod",
    url: `https://${name}`,
    fleet: true,
    routes: [{ id: "rte_shop", name: "shop", service: "web", port: 80 }],
    servers: [
      create(DomainServerSchema, {
        serverId: SERVER,
        serverName: "hz-1",
        status: create(DomainStatusSchema, { domain: name, certificate: issued }),
      }),
      create(DomainServerSchema, {
        serverId: "srv_2",
        serverName: "hz-2",
        status: create(DomainStatusSchema, { domain: name, certificate: issued }),
      }),
    ],
  });
}

function renderApp(
  fleet: ReturnType<typeof aServer>[],
  replicaIds: string[],
  domains: ReturnType<typeof fleetDomain>[],
  traffic: Record<string, ReturnType<typeof create<typeof TrafficPathSchema>>>,
  extra: Api = {},
) {
  const watch = feed<WatchServersResponse>();
  watch.push(...fleet.map(changed), snapshotComplete);
  return renderAt("/apps/svc_web", {
    resources: places(),
    ...extra,
    servers: { watchServers: watch.stream, ...extra.servers },
    services: {
      listServices: () => ({ services: [web] }),
      listServiceRevisions: () => ({ revisions: [] }),
      getServicePlacement: () => ({
        serviceId: web.id,
        name: "web",
        servers: fleet.map((s) => ({
          serverId: s.id,
          serverName: s.name,
          replica: replicaIds.includes(s.id),
          chosen: replicaIds.includes(s.id),
          eligible: s.connection === Connection.CONNECTED,
          reasonCode: replicaIds.includes(s.id) ? "runs_already" : "may_take",
        })),
        eligible: fleet.filter((s) => s.connection === Connection.CONNECTED).length,
      }),
      ...extra.services,
    },
    domains: {
      listDomains: () => ({ domains }),
      getTrafficPath: ({ domain }) => ({ path: traffic[domain] }),
      ...extra.domains,
    },
  });
}

describe("an app's replicas' traffic state (E5)", () => {
  const hz1 = aServer({ id: SERVER, name: "hz-1" });
  const hz2 = aServer({ id: "srv_2", name: "hz-2" });
  const hz3 = aServer({ id: "srv_3", name: "hz-3" });

  it("shows healthy replicas taking traffic with shares, opens Traffic path, and marks fleet domains on What runs", async () => {
    const user = userEvent.setup();
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      mesh: true,
      ingress: [
        { serverId: SERVER, serverName: "hz-1", healthy: true, share: 0.5 },
        { serverId: "srv_2", serverName: "hz-2", healthy: true, share: 0.5 },
      ],
      routes: [{ service: "web", serviceId: web.id, environment: "production", project: "default" }],
      replicas: [
        {
          service: "web",
          serverId: SERVER,
          serverName: "hz-1",
          health: HealthState.HEALTHY,
          share: 0.6,
          reachable: true,
        },
        {
          service: "web",
          serverId: "srv_2",
          serverName: "hz-2",
          health: HealthState.HEALTHY,
          share: 0.4,
          reachable: true,
        },
      ],
    });

    renderApp([hz1, hz2], [SERVER, "srv_2"], [fleetDomain()], { "shop.example.com": path });

    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("2 of 2 taking traffic");
    expect(within(replicas).getAllByText("Taking traffic")).toHaveLength(2);
    expect(replicas).toHaveTextContent(/60% of shop\.example\.com/);
    expect(replicas).toHaveTextContent(/40% of shop\.example\.com/);

    // Domain row in What runs shows Every server and a Traffic path button.
    const runs = screen.getByRole("region", { name: "What runs" });
    expect(within(runs).getByText("Every server")).toBeVisible();
    await user.click(within(runs).getByRole("button", { name: "Traffic path" }));
    expect(await screen.findByRole("dialog", { name: "Traffic path" })).toBeVisible();
  });

  it("shows draining, failing health check, unreachable fallback, private network off, and fleet address fixes", async () => {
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
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      mesh: false,
      routes: [{ service: "web", serviceId: web.id, environment: "production", project: "default" }],
      replicas: [
        {
          service: "web",
          serverId: SERVER,
          serverName: "hz-1",
          health: HealthState.HEALTHY,
          draining: true,
          reachable: true,
        },
        {
          service: "web",
          serverId: "srv_2",
          serverName: "hz-2",
          health: HealthState.UNHEALTHY,
          reachable: true,
        },
        {
          service: "web",
          serverId: "srv_3",
          serverName: "hz-3",
          health: HealthState.HEALTHY,
          share: 1,
          reachable: false,
          fleetAddressProblem: "range conflict",
          fleetAddressReason: FleetAddressReason.RANGE_CONFLICT,
          rangeConflict: {
            range: "10.233.255.192/26",
            kind: FleetRangeConflictKind.DOCKER_NETWORK,
            name: "dw_old",
            networkId: "net_1",
            leased: true,
          },
        },
      ],
    });

    renderApp(
      [hz1, hz2, hz3],
      [SERVER, "srv_2", "srv_3"],
      [fleetDomain()],
      { "shop.example.com": path },
      {
        changes: {
          planServerMesh: () => {
            plannedMesh = true;
            return { change };
          },
        },
      },
    );

    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("1 of 3 taking traffic");
    expect(within(replicas).getByText("Draining")).toBeVisible();
    expect(within(replicas).getByText("Held out for new requests")).toBeVisible();
    expect(within(replicas).getByText("Held out · failing health check")).toBeVisible();
    expect(within(replicas).getByRole("button", { name: "Move network" })).toBeVisible();
    expect(within(replicas).getByText(/Private network is off/)).toBeVisible();

    await user.click(within(replicas).getByRole("button", { name: "Set up private network" }));
    expect(plannedMesh).toBe(true);
  });

  it("shows Not taking traffic with shared Down and Waiting for its agent states and fixes", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: NOW });
    const down2 = aServer({
      id: "srv_2",
      name: "hz-2",
      connection: Connection.UNREACHABLE,
      lastSeenTime: timestampFromDate(new Date(NOW.getTime() - 6 * 60_000)),
    });
    const waiting3 = aServer({ id: "srv_3", name: "hz-3", connection: Connection.PENDING });
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      mesh: true,
      routes: [{ service: "web", serviceId: web.id, environment: "production", project: "default" }],
      replicas: [
        {
          service: "web",
          serverId: SERVER,
          serverName: "hz-1",
          health: HealthState.HEALTHY,
          share: 1,
          reachable: true,
        },
        { service: "web", serverId: "srv_2", serverName: "hz-2", health: HealthState.UNKNOWN, reachable: false },
        { service: "web", serverId: "srv_3", serverName: "hz-3", health: HealthState.UNKNOWN, reachable: false },
      ],
    });

    renderApp([hz1, down2, waiting3], [SERVER, "srv_2", "srv_3"], [fleetDomain()], { "shop.example.com": path });

    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("1 of 3 taking traffic");
    expect(within(replicas).getByText("Down")).toBeVisible();
    expect(within(replicas).getByText("Not taking traffic · Last heard 6 min ago")).toBeVisible();
    expect(within(replicas).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    expect(within(replicas).getByText("Waiting for its agent")).toBeVisible();
    expect(within(replicas).getByRole("button", { name: "Copy the start command" })).toBeVisible();
  });

  it("shows Not taking traffic yet when a fleet domain has no replicas listed, and nothing when no fleet domains exist", async () => {
    const emptyPath = create(TrafficPathSchema, {
      domain: "shop.example.com",
      mesh: true,
      routes: [{ service: "web", serviceId: web.id, environment: "production", project: "default" }],
      replicas: [],
    });
    const { unmount } = renderApp([hz1, hz2], [SERVER, "srv_2"], [fleetDomain()], { "shop.example.com": emptyPath });

    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("0 of 2 taking traffic");
    expect(within(replicas).getAllByText("Not taking traffic yet")).toHaveLength(2);
    unmount();

    // Without fleet domains, no traffic bar or Not taking traffic yet shows.
    renderApp([hz1, hz2], [SERVER], [], {});
    const plain = await screen.findByRole("region", { name: "Replicas" });
    await within(plain).findByText("hz-1");
    expect(within(plain).queryByText(/taking traffic/i)).toBeNull();
  });
});
