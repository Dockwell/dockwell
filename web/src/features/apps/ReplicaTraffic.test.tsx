// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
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
  LinkReachProblem,
  PlanAction,
  Role,
  TrafficPathSchema,
  TrafficProblem,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { anApp, places, SERVER } from "../../test/apps";
import { authState, mira } from "../../test/auth";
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

function fleetDomain(
  name = "shop.example.com",
  servers: { id: string; name: string }[] = [
    { id: SERVER, name: "hz-1" },
    { id: "srv_2", name: "hz-2" },
  ],
) {
  return create(DomainSchema, {
    name,
    environmentId: "env_prod",
    url: `https://${name}`,
    fleet: true,
    routes: [{ id: `rte_${name}`, name: name.replace(/\./g, "-"), service: "web", port: 80 }],
    servers: servers.map((s) =>
      create(DomainServerSchema, {
        serverId: s.id,
        serverName: s.name,
        status: create(DomainStatusSchema, { domain: name, certificate: issued }),
      }),
    ),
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
  const rendered = renderAt("/apps/svc_web", {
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
      listTrafficPaths: () => ({ paths: Object.values(traffic) }),
      getTrafficPath: ({ domain }) => ({ path: traffic[domain] }),
      ...extra.domains,
    },
  });
  return { ...rendered, watch };
}

describe("an app's replicas' traffic state (E5)", () => {
  const hz1 = aServer({ id: SERVER, name: "hz-1" });
  const hz2 = aServer({ id: "srv_2", name: "hz-2" });
  const hz3 = aServer({ id: "srv_3", name: "hz-3" });

  it("shows healthy replicas taking traffic with shares, batches paths, opens Traffic path, and marks Every server only when all servers serve (H3, M2)", async () => {
    const user = userEvent.setup();
    const listPaths = vi.fn(() => ({ paths: [path] }));
    const getPath = vi.fn(() => ({ path }));
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: "env_prod",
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

    const { unmount } = renderApp(
      [hz1, hz2],
      [SERVER, "srv_2"],
      [fleetDomain()],
      { "shop.example.com": path },
      { domains: { listTrafficPaths: listPaths, getTrafficPath: getPath } },
    );

    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("2 of 2 taking traffic");
    expect(within(replicas).getAllByText("Taking traffic")).toHaveLength(2);
    expect(replicas).toHaveTextContent(/60% of shop\.example\.com/);
    expect(replicas).toHaveTextContent(/40% of shop\.example\.com/);
    expect(listPaths).toHaveBeenCalledTimes(1);
    expect(getPath).not.toHaveBeenCalled();

    // All 2 of 2 fleet servers are in domain.servers -> shows Every server.
    const runs = screen.getByRole("region", { name: "What runs" });
    expect(within(runs).getByText("Every server")).toBeVisible();
    await user.click(within(runs).getByRole("button", { name: "Traffic path" }));
    expect(await screen.findByRole("dialog", { name: "Traffic path" })).toBeVisible();
    unmount();

    // M2: on a 3-server fleet where only 2 servers are in domain.servers (hz-3 is awaited/not placed),
    // What runs names the servers ("On hz-1, hz-2") instead of claiming "Every server".
    renderApp([hz1, hz2, hz3], [SERVER, "srv_2"], [fleetDomain("shop.example.com")], { "shop.example.com": path });
    const runsPartial = await screen.findByRole("region", { name: "What runs" });
    await within(runsPartial).findByText("hz-1, hz-2");
    expect(within(runsPartial).queryByText("Every server")).toBeNull();
  });

  it("marks a healthy unreachable non-ingress replica, REMOTES_CLOSED-only, and fleet-address-broken replica as Not taking traffic (H4, L2)", async () => {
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
    // Case 1: hz-1 is ingress + healthy replica; hz-3 is NOT ingress and unreachable over mesh (mesh: true, reachable: false),
    // carrying a stale sampled share > 0 (#1106).
    const unreachablePath = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: "env_prod",
      mesh: true,
      ingress: [{ serverId: SERVER, serverName: "hz-1", healthy: true, share: 1 }],
      routes: [{ service: "web", serviceId: web.id, environment: "production", project: "default" }],
      replicas: [
        {
          service: "web",
          serverId: SERVER,
          serverName: "hz-1",
          health: HealthState.HEALTHY,
          share: 0.65,
          reachable: true,
        },
        {
          service: "web",
          serverId: "srv_3",
          serverName: "hz-3",
          health: HealthState.HEALTHY,
          share: 0.35,
          reachable: false,
        },
      ],
    });

    const { unmount } = renderApp(
      [hz1, hz3],
      [SERVER, "srv_3"],
      [fleetDomain("shop.example.com", [{ id: SERVER, name: "hz-1" }])],
      { "shop.example.com": unreachablePath },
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
    await within(replicas).findByText("1 of 2 taking traffic");
    expect(within(replicas).getAllByText("Taking traffic")).toHaveLength(1);
    expect(replicas).toHaveTextContent(/65% of shop\.example\.com/);
    expect(replicas).not.toHaveTextContent(/35% of shop\.example\.com/);
    expect(within(replicas).getByText("Not taking traffic")).toBeVisible();
    expect(within(replicas).getByText("Its own server alone reaches it")).toBeVisible();
    // F18: private network is already running (mesh: true), so offer Review network plan instead of Set up private network.
    expect(within(replicas).queryByRole("button", { name: "Set up private network" })).toBeNull();
    await user.click(within(replicas).getByRole("button", { name: "Review network plan" }));
    expect(plannedMesh).toBe(true);
    unmount();

    // Case 2: every ingress is REMOTES_CLOSED, and hz-2 is not ingress -> hz-2 is Not taking traffic.
    // Case 3: hz-3 is not ingress and has a fleet address problem -> hz-3 is Not taking traffic.
    const blockedPath = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: "env_prod",
      mesh: true,
      ingress: [
        {
          serverId: SERVER,
          serverName: "hz-1",
          healthy: true,
          problem: TrafficProblem.REMOTES_CLOSED,
          share: 1,
        },
      ],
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
        {
          service: "web",
          serverId: "srv_2",
          serverName: "hz-2",
          health: HealthState.HEALTHY,
          share: 0,
          reachable: true,
        },
        {
          service: "web",
          serverId: "srv_3",
          serverName: "hz-3",
          health: HealthState.HEALTHY,
          share: 0,
          reachable: true,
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
      [fleetDomain("shop.example.com", [{ id: SERVER, name: "hz-1" }])],
      { "shop.example.com": blockedPath },
    );
    const replicas2 = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas2).findByText("1 of 3 taking traffic");
    expect(within(replicas2).getAllByText("Taking traffic")).toHaveLength(1);
    expect(within(replicas2).getAllByText("Not taking traffic")).toHaveLength(2);
    expect(within(replicas2).getByText("No ingress server can reach it")).toBeVisible();
    expect(within(replicas2).getByRole("button", { name: "Move network" })).toBeVisible();
  });

  it("hides Set up private network when mesh is running and a replica has a range conflict, and drops self-referential Open app links (F18, F19)", async () => {
    const conflictAndProblems = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: "env_prod",
      mesh: true,
      ingress: [{ serverId: SERVER, serverName: "hz-1", healthy: true, share: 1 }],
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
        {
          service: "web",
          serverId: "srv_2",
          serverName: "hz-2",
          health: HealthState.HEALTHY,
          share: 0,
          reachable: false,
          fleetAddressProblem: "range conflict",
          fleetAddressReason: FleetAddressReason.RANGE_CONFLICT,
          rangeConflict: {
            range: "10.200.3.0/24",
            kind: FleetRangeConflictKind.UNSPECIFIED,
            name: "",
          },
        },
        {
          service: "web",
          serverId: "srv_3",
          serverName: "hz-3",
          health: HealthState.HEALTHY,
          share: 0,
          reachable: false,
          fleetAddressProblem: "not answering",
          fleetAddressReason: FleetAddressReason.NOT_ANSWERING,
        },
      ],
    });
    const { unmount } = renderApp(
      [hz1, hz2, hz3],
      [SERVER, "srv_2", "srv_3"],
      [fleetDomain("shop.example.com", [{ id: SERVER, name: "hz-1" }])],
      { "shop.example.com": conflictAndProblems },
    );
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("1 of 3 taking traffic");
    // F18: mesh is already running and both unreachable replicas have explicit problems below.
    expect(within(replicas).queryByRole("button", { name: "Set up private network" })).toBeNull();
    expect(within(replicas).queryByRole("button", { name: "Review network plan" })).toBeNull();
    expect(within(replicas).getByRole("link", { name: "How to clear the conflict" })).toBeVisible();
    // F19 & N4: already on /apps/svc_web, so NOT_ANSWERING drops the self-referential Open app link
    // and falls back to the listen-address docs.
    expect(within(replicas).getByText(/Its fleet address doesn't answer/)).toBeVisible();
    expect(within(replicas).queryByRole("link", { name: "Open app" })).toBeNull();
    expect(within(replicas).getByRole("link", { name: "How to make it answer" })).toHaveAttribute(
      "href",
      expect.stringContaining("#make-the-app-answer-on-its-fleet-address"),
    );
    unmount();

    // F19: NO_BRIDGE for a developer (cannot edit Compose) falls back to docs instead of a self-referential Open app link.
    const noBridgePath = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: "env_prod",
      mesh: true,
      ingress: [{ serverId: SERVER, serverName: "hz-1", healthy: true, share: 1 }],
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
        {
          service: "web",
          serverId: "srv_2",
          serverName: "hz-2",
          health: HealthState.HEALTHY,
          share: 0,
          reachable: false,
          fleetAddressProblem: "no bridge",
          fleetAddressReason: FleetAddressReason.NO_BRIDGE,
        },
      ],
    });
    renderApp(
      [hz1, hz2],
      [SERVER, "srv_2"],
      [fleetDomain("shop.example.com", [{ id: SERVER, name: "hz-1" }])],
      { "shop.example.com": noBridgePath },
      { auth: { getAuthState: () => authState({ user: { ...mira, role: Role.DEVELOPER } }) } },
    );
    const replicasDev = await screen.findByRole("region", { name: "Replicas" });
    await within(replicasDev).findByText(/It's on no Docker bridge/);
    expect(within(replicasDev).queryByRole("link", { name: "Open app" })).toBeNull();
    expect(within(replicasDev).getByRole("link", { name: "How to put it on a bridge" })).toBeVisible();
  });

  it("shows draining, failing health check, local-ingress fallback, private network off, and fleet address fixes", async () => {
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
      environmentId: "env_prod",
      mesh: false,
      ingress: [
        { serverId: SERVER, serverName: "hz-1", healthy: true, share: 0 },
        { serverId: "srv_3", serverName: "hz-3", healthy: true, share: 1 },
      ],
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
      environmentId: "env_prod",
      mesh: true,
      ingress: [{ serverId: SERVER, serverName: "hz-1", healthy: true, share: 1 }],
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

  it("shows an error with Try again when reading fleet traffic fails, and recovers on retry (M3)", async () => {
    const user = userEvent.setup();
    let fail = true;
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: "env_prod",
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
          share: 0.5,
          reachable: true,
        },
        {
          service: "web",
          serverId: "srv_2",
          serverName: "hz-2",
          health: HealthState.HEALTHY,
          share: 0.5,
          reachable: true,
        },
      ],
    });
    renderApp(
      [hz1, hz2],
      [SERVER, "srv_2"],
      [fleetDomain()],
      { "shop.example.com": path },
      {
        domains: {
          listTrafficPaths: () => {
            if (fail) throw new ConnectError("agent unavailable", Code.Unavailable);
            return { paths: [path] };
          },
        },
      },
    );

    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("Could not read fleet traffic.");
    fail = false;
    await user.click(within(replicas).getByRole("button", { name: "Try again" }));
    await within(replicas).findByText("2 of 2 taking traffic");
  });

  it("shows Not taking traffic yet when a fleet domain has no replicas listed, and nothing when no fleet domains exist", async () => {
    const emptyPath = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: "env_prod",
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

  it("overlays live WatchServers Down state on ingress and refetches once when a server goes down (N1)", async () => {
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: "env_prod",
      mesh: true,
      // hz-1 is the only ingress; hz-2 is a non-ingress replica taking remote traffic through hz-1.
      ingress: [{ serverId: SERVER, serverName: "hz-1", healthy: true, share: 1 }],
      routes: [{ service: "web", serviceId: web.id, environment: "production", project: "default" }],
      replicas: [
        {
          service: "web",
          serverId: SERVER,
          serverName: "hz-1",
          health: HealthState.HEALTHY,
          share: 0.5,
          reachable: true,
        },
        {
          service: "web",
          serverId: "srv_2",
          serverName: "hz-2",
          health: HealthState.HEALTHY,
          share: 0.5,
          reachable: true,
        },
      ],
    });
    const listPaths = vi.fn(() => ({ paths: [path] }));

    const { watch } = renderApp(
      [hz1, hz2],
      [SERVER, "srv_2"],
      [fleetDomain("shop.example.com", [{ id: SERVER, name: "hz-1" }])],
      { "shop.example.com": path },
      { domains: { listTrafficPaths: listPaths } },
    );

    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("2 of 2 taking traffic");
    expect(listPaths).toHaveBeenCalledTimes(1);

    // hz-1 goes down over WatchServers: hz-1 is Down/Not taking traffic AND hz-2 loses its only live ingress immediately.
    const down1 = aServer({ id: SERVER, name: "hz-1", connection: Connection.UNREACHABLE });
    watch.push(changed(down1));

    await within(replicas).findByText("0 of 2 taking traffic");
    expect(within(replicas).getByText("No ingress server can reach it")).toBeVisible();
    await screen.findByRole("button", { name: "Copy the restart command" });
    await new Promise((r) => setTimeout(r, 400));
    expect(listPaths).toHaveBeenCalledTimes(2);
  });

  it("shows Not taking traffic from a second fleet domain with its reason and action instead of going silent or showing a stale share (M1, L2)", async () => {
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
    // Case A: hz-1 takes traffic on a.example.com (60%), while on b.example.com its only ingress (hz-2) is REMOTES_CLOSED
    // and hz-1 carries a stale sampled share (35%).
    const pathA = create(TrafficPathSchema, {
      domain: "a.example.com",
      environmentId: "env_prod",
      mesh: true,
      ingress: [{ serverId: SERVER, serverName: "hz-1", healthy: true, share: 1 }],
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
      ],
    });
    const pathBBlocked = create(TrafficPathSchema, {
      domain: "b.example.com",
      environmentId: "env_prod",
      mesh: true,
      ingress: [
        {
          serverId: "srv_2",
          serverName: "hz-2",
          healthy: true,
          problem: TrafficProblem.REMOTES_CLOSED,
          share: 1,
        },
      ],
      routes: [{ service: "web", serviceId: web.id, environment: "production", project: "default" }],
      replicas: [
        {
          service: "web",
          serverId: SERVER,
          serverName: "hz-1",
          health: HealthState.HEALTHY,
          share: 0.35,
          reachable: true,
        },
      ],
    });

    const { unmount } = renderApp(
      [hz1, hz2],
      [SERVER],
      [
        fleetDomain("a.example.com", [{ id: SERVER, name: "hz-1" }]),
        fleetDomain("b.example.com", [{ id: "srv_2", name: "hz-2" }]),
      ],
      { "a.example.com": pathA, "b.example.com": pathBBlocked },
    );

    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("1 of 1 taking traffic");
    // Summary bar is degraded when any fleet domain cannot reach the replica.
    expect(within(replicas).getByText("1 of 1 taking traffic").closest(".dw-status")).toHaveClass("dw-tone-warning");
    expect(replicas).toHaveTextContent(/60% of a\.example\.com/);
    // L2: stale share from the non-taking domain must not show.
    expect(replicas).not.toHaveTextContent(/35% of b\.example\.com/);
    expect(replicas).toHaveTextContent(/Not taking traffic from b\.example\.com/);
    expect(within(replicas).getByText("No ingress server can reach it")).toBeVisible();
    unmount();

    // Case B: hz-1 takes a.example.com via local ingress, while on b.example.com and c.example.com (mesh on, remote
    // ingress hz-2) hz-1 is unreachable with stale shares -> offers ONE Review network plan button for the row (M1, R2).
    const pathBUnreachable = create(TrafficPathSchema, {
      domain: "b.example.com",
      environmentId: "env_prod",
      mesh: true,
      ingress: [{ serverId: "srv_2", serverName: "hz-2", healthy: true, share: 1 }],
      routes: [{ service: "web", serviceId: web.id, environment: "production", project: "default" }],
      replicas: [
        {
          service: "web",
          serverId: SERVER,
          serverName: "hz-1",
          health: HealthState.HEALTHY,
          share: 0.25,
          reachable: false,
        },
      ],
    });
    const pathCUnreachable = create(TrafficPathSchema, {
      ...pathBUnreachable,
      domain: "c.example.com",
    });
    renderApp(
      [hz1, hz2],
      [SERVER],
      [
        fleetDomain("a.example.com", [{ id: SERVER, name: "hz-1" }]),
        fleetDomain("b.example.com", [{ id: "srv_2", name: "hz-2" }]),
        fleetDomain("c.example.com", [{ id: "srv_2", name: "hz-2" }]),
      ],
      { "a.example.com": pathA, "b.example.com": pathBUnreachable, "c.example.com": pathCUnreachable },
      {
        changes: {
          planServerMesh: () => {
            plannedMesh = true;
            return { change };
          },
        },
      },
    );

    const replicas2 = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas2).findByText("1 of 1 taking traffic");
    expect(replicas2).toHaveTextContent(/Not taking traffic from b\.example\.com/);
    expect(replicas2).toHaveTextContent(/Not taking traffic from c\.example\.com/);
    expect(replicas2).not.toHaveTextContent(/25% of (b|c)\.example\.com/);
    expect(within(replicas2).getAllByText("Its own server alone reaches it")).toHaveLength(2);
    const planButtons = within(replicas2).getAllByRole("button", { name: "Review network plan" });
    expect(planButtons).toHaveLength(1);
    await user.click(planButtons[0] as HTMLElement);
    expect(plannedMesh).toBe(true);
  });

  it("holds out a replica whose database link fails, with why and its fix, and keeps one where every replica fails (ADR 0134)", async () => {
    const held = (passedOver: boolean, problem = LinkReachProblem.NO_PATH) =>
      create(TrafficPathSchema, {
        domain: "shop.example.com",
        environmentId: "env_prod",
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
            share: 1,
            reachable: true,
          },
          {
            service: "web",
            serverId: "srv_2",
            serverName: "hz-2",
            health: HealthState.HEALTHY,
            share: 0,
            reachable: true,
            linkHold: {
              link: "db",
              database: "shared-db",
              databaseId: "svc_shared-db",
              databaseServerId: "srv_3",
              databaseServer: "hz-3",
              problem,
              problemPort: 5432,
              passedOver,
            },
          },
        ],
      });
    const { unmount } = renderApp([hz1, hz2, hz3], [SERVER, "srv_2"], [fleetDomain()], {
      "shop.example.com": held(true),
    });
    const replicas = await screen.findByRole("region", { name: "Replicas" });
    await within(replicas).findByText("1 of 2 taking traffic");
    expect(within(replicas).getByText("Held out · can't reach shared-db")).toBeVisible();
    expect(replicas).toHaveTextContent("hz-2 has no working path to hz-3");
    // Each server's name breaks whole (the review's N1).
    expect(within(replicas).getByText("hz-3", { selector: ".traffic-nowrap" })).toBeVisible();
    expect(within(replicas).getByRole("link", { name: "Open private network" })).toHaveAttribute("href", "/servers");
    expect(within(replicas).queryByText("No ingress server can reach it")).toBeNull();
    unmount();

    // Every replica fails: ingress keeps sending to it, and says why, with the database's logs a step away for
    // someone who can see the database.
    const sharedDB = anApp("shared-db", "postgres:17");
    const { unmount: unmountKept } = renderApp(
      [hz1, hz2, hz3],
      [SERVER, "srv_2"],
      [fleetDomain()],
      { "shop.example.com": held(false, LinkReachProblem.REFUSED) },
      { services: { listServices: () => ({ services: [web, sharedDB] }) } },
    );
    const kept = await screen.findByRole("region", { name: "Replicas" });
    await within(kept).findByText("2 of 2 taking traffic");
    expect(within(kept).getByText("Kept · no replica reaches shared-db")).toBeVisible();
    expect(within(kept).getByText("shared-db doesn't take connections on port 5432")).toBeVisible();
    expect(await within(kept).findByRole("link", { name: "Open shared-db's logs" })).toHaveAttribute(
      "href",
      "/apps/svc_shared-db/logs",
    );
    unmountKept();
    // Someone who can't see the database isn't offered its logs (the review's L8).
    renderApp([hz1, hz2, hz3], [SERVER, "srv_2"], [fleetDomain()], {
      "shop.example.com": held(false, LinkReachProblem.REFUSED),
    });
    const unseen = await screen.findByRole("region", { name: "Replicas" });
    await within(unseen).findByText("Kept · no replica reaches shared-db");
    expect(within(unseen).queryByRole("link", { name: "Open shared-db's logs" })).toBeNull();
  });
});
