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
  PlanAction,
  TrafficAwaitedReason,
  TrafficBalancing,
  TrafficPathSchema,
  TrafficProblem,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { anApp, ENV } from "../../test/apps";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

afterEach(() => {
  vi.useRealTimers();
});

const NOW = new Date(2026, 10, 4, 12, 0);

const issued = create(CertificateSchema, {
  state: CertificateState.ISSUED,
  expireTime: timestampFromDate(new Date(2027, 1, 1)),
});

function aFleetDomain(name: string, servers: { id: string; name: string; stale?: boolean }[]) {
  return create(DomainSchema, {
    name,
    environmentId: ENV,
    url: `https://${name}`,
    fleet: true,
    routes: [{ id: `rte_${name}`, name: name.replace(/\./g, "-"), service: "web", port: 80 }],
    servers: servers.map((s) =>
      create(DomainServerSchema, {
        serverId: s.id,
        serverName: s.name,
        stale: s.stale ?? false,
        status: create(DomainStatusSchema, { domain: name, certificate: issued }),
      }),
    ),
  });
}

function renderDomains(
  fleet: ReturnType<typeof aServer>[],
  domains: ReturnType<typeof aFleetDomain>[],
  traffic: Record<string, ReturnType<typeof create<typeof TrafficPathSchema>>>,
  extra: Api = {},
) {
  const watch = feed<WatchServersResponse>();
  watch.push(...fleet.map(changed), snapshotComplete);
  return renderAt("/domains", {
    ...extra,
    servers: { watchServers: watch.stream, ...extra.servers },
    services: { listServices: () => ({ services: [anApp("web", "nginx:1.27")] }), ...extra.services },
    domains: {
      listDomains: () => ({ domains }),
      getTrafficPath: ({ domain }) => ({ path: traffic[domain] }),
      ...extra.domains,
    },
  });
}

describe("Domains fleet serving view (E4)", () => {
  const web1 = aServer({ id: "srv_1", name: "web-1", connection: Connection.CONNECTED });
  const web2 = aServer({ id: "srv_2", name: "web-2", connection: Connection.CONNECTED });
  const web3 = aServer({ id: "srv_3", name: "web-3", connection: Connection.CONNECTED });

  it("shows serving servers, entry method, Ingress side panel, and opens Traffic path directly", async () => {
    const user = userEvent.setup();
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      mesh: true,
      balancing: TrafficBalancing.LEAST_CONNECTIONS,
      probeSeconds: 2,
      drainSeconds: 30,
      entry: {
        provider: "cloudflare",
        zone: "example.com",
        proxied: true,
        records: [
          { type: "A", address: "192.0.2.10", serverId: "srv_1", serverName: "web-1" },
          { type: "A", address: "192.0.2.20", serverId: "srv_2", serverName: "web-2" },
        ],
      },
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
        { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.5 },
      ],
      routes: [{ service: "web", serviceId: "svc_web", environment: "production", project: "default" }],
    });

    renderDomains(
      [web1, web2],
      [
        aFleetDomain("shop.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "shop.example.com": path },
    );

    const row = await screen.findByRole("row", { name: /shop\.example\.com/ });
    await within(row).findByText("2 of 2 serving");
    expect(within(row).getByText("web-1")).toBeVisible();
    expect(within(row).getByText("web-2")).toBeVisible();
    expect(within(row).getByText(/Cloudflare, proxied/)).toBeVisible();

    const ingressPanel = screen.getByRole("region", { name: "Ingress" });
    expect(within(ingressPanel).getByText("2 of 2 serving")).toBeVisible();
    expect(within(ingressPanel).getByRole("link", { name: "web-1" })).toHaveAttribute("href", "/servers/srv_1");

    await user.click(within(row).getByRole("button", { name: "Traffic path" }));
    expect(await screen.findByRole("dialog", { name: "Traffic path" })).toBeVisible();
  });

  it("shows local-only fallback, withdrawn DNS records, and private network off with Set up private network", async () => {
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
      domain: "api.example.com",
      mesh: false,
      entry: {
        provider: "cloudflare",
        zone: "example.com",
        records: [
          { type: "A", address: "192.0.2.10", serverId: "srv_1", serverName: "web-1" },
          { type: "A", address: "192.0.2.20", serverId: "srv_2", serverName: "web-2", withdrawn: true },
        ],
      },
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.7 },
        {
          serverId: "srv_2",
          serverName: "web-2",
          healthy: true,
          problem: TrafficProblem.REMOTES_CLOSED,
          share: 0.3,
        },
      ],
    });

    renderDomains(
      [web1, web2],
      [
        aFleetDomain("api.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "api.example.com": path },
      {
        changes: {
          planServerMesh: () => {
            plannedMesh = true;
            return { change };
          },
        },
      },
    );

    const row = await screen.findByRole("row", { name: /api\.example\.com/ });
    await within(row).findByText("2 of 2 serving");
    expect(within(row).getByText(/Direct DNS · 1 record out/)).toBeVisible();
    expect(within(row).getByText("Own replicas only (can't reach other servers)")).toBeVisible();
    expect(within(row).getByText("Private network off")).toBeVisible();

    await user.click(within(row).getByRole("button", { name: "Set up private network" }));
    expect(plannedMesh).toBe(true);
  });

  it("shows a server that is down with the shared state word, Last heard, and restart fix", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: NOW });
    const down3 = aServer({
      id: "srv_3",
      name: "web-3",
      connection: Connection.UNREACHABLE,
      lastSeenTime: timestampFromDate(new Date(NOW.getTime() - 4 * 60_000)),
    });
    const path = create(TrafficPathSchema, {
      domain: "app.example.com",
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 1 },
        { serverId: "srv_3", serverName: "web-3", healthy: false, problem: TrafficProblem.OFFLINE, stale: true },
      ],
    });

    renderDomains(
      [web1, down3],
      [
        aFleetDomain("app.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_3", name: "web-3" },
        ]),
      ],
      { "app.example.com": path },
    );

    const row = await screen.findByRole("row", { name: /app\.example\.com/ });
    await within(row).findByText("1 of 2 serving");
    expect(within(row).getByText("Down · Last heard 4 min ago")).toBeVisible();
    expect(within(row).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
  });

  it("shows a server waiting for its agent and an awaited server with outdated agent action", async () => {
    const waiting2 = aServer({ id: "srv_2", name: "web-2", connection: Connection.PENDING });
    const path = create(TrafficPathSchema, {
      domain: "wait.example.com",
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 1 },
        { serverId: "srv_2", serverName: "web-2", healthy: false, problem: TrafficProblem.WAITING_AGENT },
      ],
      awaiting: [{ serverId: "srv_3", serverName: "web-3", reason: TrafficAwaitedReason.OLD_AGENT }],
    });

    renderDomains(
      [web1, waiting2, web3],
      [
        aFleetDomain("wait.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "wait.example.com": path },
    );

    const row = await screen.findByRole("row", { name: /wait\.example\.com/ });
    await within(row).findByText("1 of 2 serving");
    expect(within(row).getByText("Waiting for its agent")).toBeVisible();
    expect(within(row).getByRole("button", { name: "Copy the start command" })).toBeVisible();
    expect(within(row).getByText("Outdated agent")).toBeVisible();
    expect(within(row).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_3&action=upgrade",
    );
  });

  it("shows No ingress server when a fleet domain has no ingress or awaiting servers, and works on a phone", async () => {
    const emptyPath = create(TrafficPathSchema, { domain: "empty.example.com", mesh: true });
    const { unmount } = renderDomains(
      [web1, web2],
      [aFleetDomain("empty.example.com", [{ id: "srv_1", name: "web-1" }])],
      {
        "empty.example.com": emptyPath,
      },
    );
    const row = await screen.findByRole("row", { name: /empty\.example\.com/ });
    await within(row).findByText("No ingress server");
    unmount();

    onPhone();
    const user = userEvent.setup();
    const livePath = create(TrafficPathSchema, {
      domain: "mobile.example.com",
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
        { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.5 },
      ],
    });
    renderDomains(
      [web1, web2],
      [
        aFleetDomain("mobile.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "mobile.example.com": livePath },
    );
    await waitFor(() => expect(screen.getByText("2 of 2 serving")).toBeVisible());
    await user.click(screen.getByRole("button", { name: "Traffic path" }));
    expect(await screen.findByRole("dialog", { name: "Traffic path" })).toBeVisible();
  });
});
