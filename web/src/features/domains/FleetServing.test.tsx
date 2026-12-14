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
  DnsMovePhase,
  DnsProviderInfoSchema,
  DnsProviderMoveAction,
  DomainSchema,
  DomainServerSchema,
  DomainStatusSchema,
  PlanAction,
  ResourceSchema,
  RouteWay,
  TrafficAwaitedReason,
  TrafficBalancing,
  TrafficDnsMoveBatchSchema,
  TrafficDnsMoveRenewal_Reason,
  TrafficPathSchema,
  TrafficProblem,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { anApp, ENV, places } from "../../test/apps";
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
  const rendered = renderAt("/domains", {
    ...extra,
    resources: { ...places(), ...extra.resources },
    servers: { watchServers: watch.stream, ...extra.servers },
    services: { listServices: () => ({ services: [anApp("web", "nginx:1.27")] }), ...extra.services },
    domains: {
      listDomains: () => ({ domains }),
      listTrafficPaths: () => ({ paths: Object.values(traffic) }),
      getTrafficPath: ({ domain }) => ({ path: traffic[domain] }),
      ...extra.domains,
    },
  });
  return { ...rendered, watch };
}

describe("Domains fleet serving view (E4)", () => {
  const web1 = aServer({ id: "srv_1", name: "web-1", connection: Connection.CONNECTED });
  const web2 = aServer({ id: "srv_2", name: "web-2", connection: Connection.CONNECTED });
  const web3 = aServer({ id: "srv_3", name: "web-3", connection: Connection.CONNECTED });

  it("shows serving servers, entry method, Ingress side panel, batches paths into one RPC, and opens Traffic path", async () => {
    const user = userEvent.setup();
    const listPaths = vi.fn(() => ({ paths: [path1, path2] }));
    const getPath = vi.fn(({ domain }: { domain: string }) => ({
      path: domain === "shop.example.com" ? path1 : path2,
    }));
    const path1 = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: ENV,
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
    const path2 = create(TrafficPathSchema, {
      domain: "blog.example.com",
      environmentId: ENV,
      mesh: true,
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
        aFleetDomain("blog.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "shop.example.com": path1, "blog.example.com": path2 },
      { domains: { listTrafficPaths: listPaths, getTrafficPath: getPath } },
    );

    const row = await screen.findByRole("row", { name: /shop\.example\.com/ });
    await within(row).findByText("2 of 2 serving");
    expect(within(row).getByText("web-1")).toBeVisible();
    expect(within(row).getByText("web-2")).toBeVisible();
    expect(within(row).getByText(/Cloudflare, proxied/)).toBeVisible();
    // F14: Routes to does not duplicate the serving server names already listed in the Domain cell.
    expect(row.querySelector(".domains-where")).toBeNull();

    // H3: both fleet domains loaded via ONE ListTrafficPaths RPC, zero per-domain GetTrafficPath calls on mount.
    expect(listPaths).toHaveBeenCalledTimes(1);
    expect(getPath).not.toHaveBeenCalled();

    const ingressPanel = screen.getByRole("region", { name: "Ingress" });
    expect(within(ingressPanel).getByText("2 of 2 serving")).toBeVisible();
    expect(within(ingressPanel).getByRole("link", { name: "web-1" })).toHaveAttribute("href", "/servers/srv_1");

    await user.click(within(row).getByRole("button", { name: "Traffic path" }));
    expect(await screen.findByRole("dialog", { name: "Traffic path" })).toBeVisible();
  });

  it("counts REMOTES_CLOSED and partial-serving servers as serving with degraded status and non-contradictory healthy count (H2, L2, F14, F15)", async () => {
    const user = userEvent.setup();
    const path1 = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        {
          serverId: "srv_1",
          serverName: "web-1",
          healthy: true,
          problem: TrafficProblem.REMOTES_CLOSED,
          share: 0.5,
        },
        {
          serverId: "srv_2",
          serverName: "web-2",
          healthy: true,
          problem: TrafficProblem.REMOTES_CLOSED,
          share: 0.5,
        },
      ],
    });

    const { unmount } = renderDomains(
      [web1, web2],
      [
        aFleetDomain("shop.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "shop.example.com": path1 },
    );

    const row = await screen.findByRole("row", { name: /shop\.example\.com/ });
    await within(row).findByText("2 of 2 serving");
    // F14 + L3 + L5: multiple server issues collapse behind one disclosure carrying the worst status mark,
    // and aria-controls is only set once the list is mounted.
    const toggle = within(row).getByRole("button", { name: "2 servers need attention" });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(toggle).not.toHaveAttribute("aria-controls");
    expect(toggle.querySelector(".dw-status")).toHaveClass("dw-tone-warning");
    expect(within(row).queryByText("It can't reach replicas on other servers")).toBeNull();
    await user.click(toggle);
    expect(toggle).toHaveAttribute("aria-expanded", "true");
    const controlsId = toggle.getAttribute("aria-controls");
    expect(controlsId).toBeTruthy();
    expect(document.getElementById(controlsId as string)).toBeVisible();
    // L2: same words as TrafficPath.tsx on both the row and the Ingress panel.
    expect(within(row).getAllByText("It can't reach replicas on other servers")).toHaveLength(2);

    const ingressPanel = screen.getByRole("region", { name: "Ingress" });
    const summaryBadge = within(ingressPanel).getByText("2 of 2 serving").closest(".dw-status");
    expect(summaryBadge).toHaveClass("dw-tone-warning");
    expect(within(ingressPanel).getByText("0 healthy")).toBeVisible();
    unmount();

    // Also verify a server serving 1 of 2 domains still counts as serving (with degraded panel status and healthy count).
    const pA = create(TrafficPathSchema, {
      domain: "a.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
        { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.5 },
      ],
    });
    const pB = create(TrafficPathSchema, {
      domain: "b.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: false, problem: TrafficProblem.NOT_SERVING },
        { serverId: "srv_2", serverName: "web-2", healthy: true, share: 1 },
      ],
    });
    renderDomains(
      [web1, web2],
      [
        aFleetDomain("a.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
        aFleetDomain("b.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "a.example.com": pA, "b.example.com": pB },
    );
    const panel2 = await screen.findByRole("region", { name: "Ingress" });
    const badge2 = (await within(panel2).findByText("2 of 2 serving")).closest(".dw-status");
    expect(badge2).toHaveClass("dw-tone-warning");
    expect(within(panel2).getByText("1 healthy")).toBeVisible();
    expect(within(panel2).getByText("1 of 2")).toBeVisible();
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
      environmentId: ENV,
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
    expect(within(row).getByText("It can't reach replicas on other servers")).toBeVisible();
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
      environmentId: ENV,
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

  it("uses shared awaited words, counts awaited servers in Ingress, and collapses multi-server row issues (M1, M4, F14, F15)", async () => {
    const user = userEvent.setup();
    const waiting2 = aServer({ id: "srv_2", name: "web-2", connection: Connection.PENDING });
    const down4 = aServer({ id: "srv_4", name: "web-4", connection: Connection.UNREACHABLE });
    const degraded5 = aServer({ id: "srv_5", name: "web-5", connection: Connection.CONNECTED });
    const path = create(TrafficPathSchema, {
      domain: "wait.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.6 },
        {
          serverId: "srv_5",
          serverName: "web-5",
          healthy: true,
          problem: TrafficProblem.REMOTES_CLOSED,
          share: 0.4,
        },
        { serverId: "srv_2", serverName: "web-2", healthy: false, problem: TrafficProblem.WAITING_AGENT },
      ],
      awaiting: [
        { serverId: "srv_3", serverName: "web-3", reason: TrafficAwaitedReason.OLD_AGENT },
        { serverId: "srv_4", serverName: "web-4", reason: TrafficAwaitedReason.DOWN },
      ],
    });

    renderDomains(
      [web1, waiting2, web3, down4, degraded5],
      [
        aFleetDomain("wait.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_5", name: "web-5" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "wait.example.com": path },
    );

    const row = await screen.findByRole("row", { name: /wait\.example\.com/ });
    await within(row).findByText("2 of 3 serving");

    // F14 + L3: multiple server issues collapse behind one toggle carrying the worst status (down -> critical);
    // clicking expands them with all actions.
    const toggle = within(row).getByRole("button", { name: "4 servers need attention" });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(toggle.querySelector(".dw-status")).toHaveClass("dw-tone-critical");
    await user.click(toggle);
    expect(within(row).getByText("Waiting for its agent")).toBeVisible();
    expect(within(row).getByRole("button", { name: "Copy the start command" })).toBeVisible();
    // M1: exact same awaited wording as TrafficPath.tsx.
    expect(within(row).getByText("Back · its agent is too old to serve wait.example.com")).toBeVisible();
    expect(within(row).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_3&action=upgrade",
    );
    // M4: awaited down server web-4 gets its restart command button on BOTH row and Ingress panel.
    expect(within(row).getByText("Down · added when it's back")).toBeVisible();
    expect(within(row).getByRole("button", { name: "Copy the restart command" })).toBeVisible();

    const ingressPanel = screen.getByRole("region", { name: "Ingress" });
    // F15: 2 of 5 serving · 1 healthy (never "2 of 5 serving 4 with problems") and awaited rows show 0 of 1.
    expect(within(ingressPanel).getByText("2 of 5 serving")).toBeVisible();
    expect(within(ingressPanel).getByText("1 healthy")).toBeVisible();
    expect(ingressPanel).not.toHaveTextContent(/with problems/);
    expect(within(ingressPanel).getByText("Down · added when it's back")).toBeVisible();
    expect(within(ingressPanel).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    const awaitedRow3 = within(ingressPanel).getByRole("link", { name: "web-3" }).closest("li") as HTMLElement;
    expect(within(awaitedRow3).getByText("0 of 1")).toBeVisible();
    const awaitedRow4 = within(ingressPanel).getByRole("link", { name: "web-4" }).closest("li") as HTMLElement;
    expect(within(awaitedRow4).getByText("0 of 1")).toBeVisible();
  });

  it("keeps Routes to server names on a fleet domain's second route row on desktop (M2)", async () => {
    const twoRoutes = create(DomainSchema, {
      name: "shop.example.com",
      environmentId: ENV,
      url: "https://shop.example.com",
      fleet: true,
      routes: [
        { id: "rte_root", name: "root", path: "", service: "web", port: 80 },
        { id: "rte_api", name: "api", path: "/api", service: "web", port: 80 },
      ],
      servers: [
        create(DomainServerSchema, {
          serverId: "srv_1",
          serverName: "web-1",
          status: create(DomainStatusSchema, { domain: "shop.example.com", certificate: issued }),
        }),
        create(DomainServerSchema, {
          serverId: "srv_2",
          serverName: "web-2",
          status: create(DomainStatusSchema, { domain: "shop.example.com", certificate: issued }),
        }),
      ],
    });
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
        { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.5 },
      ],
    });

    renderDomains([web1, web2, web3], [twoRoutes], { "shop.example.com": path });

    const rootRow = await screen.findByRole("row", { name: /^shop\.example\.com(?!\/api)/ });
    await within(rootRow).findByText("2 of 2 serving");
    expect(rootRow.querySelector(".domains-where")).toBeNull();

    const apiRow = screen.getByRole("row", { name: /shop\.example\.com\/api/ });
    expect(apiRow.querySelector(".domains-where")).toHaveTextContent("web-1, web-2");
  });

  it("uses one consistent zh-CN wording for local-only private-network-off replicas and healthy server counts (F16, L1)", async () => {
    await activateLocale("zh-CN");
    try {
      const path = create(TrafficPathSchema, {
        domain: "blog.example.com",
        environmentId: ENV,
        mesh: false,
        ingress: [
          { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
          {
            serverId: "srv_2",
            serverName: "web-2",
            healthy: true,
            problem: TrafficProblem.REMOTES_CLOSED,
            share: 0.5,
          },
        ],
      });
      renderDomains(
        [web1, web2],
        [
          aFleetDomain("blog.example.com", [
            { id: "srv_1", name: "web-1" },
            { id: "srv_2", name: "web-2" },
          ]),
        ],
        { "blog.example.com": path },
      );
      const row = await screen.findByRole("row", { name: /blog\.example\.com/ });
      expect(await within(row).findByText("每台服务器只将流量发往自己的副本")).toBeVisible();
      const ingressPanel = screen.getByRole("region", { name: "入口" });
      expect(within(ingressPanel).getByText("1 台健康")).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });

  it("keeps the Ingress panel summed across all fleet domains even when the list is filtered (M5)", async () => {
    const user = userEvent.setup();
    const pathShop = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
        { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.5 },
      ],
    });
    const pathBlog = create(TrafficPathSchema, {
      domain: "blog.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
        { serverId: "srv_3", serverName: "web-3", healthy: true, share: 0.5 },
      ],
    });

    renderDomains(
      [web1, web2, web3],
      [
        aFleetDomain("shop.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
        aFleetDomain("blog.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_3", name: "web-3" },
        ]),
      ],
      { "shop.example.com": pathShop, "blog.example.com": pathBlog },
    );

    await screen.findByRole("row", { name: /shop\.example\.com/ });
    const search = screen.getByRole("searchbox", { name: /Filter domains/i });
    await user.type(search, "shop");
    await waitFor(() => expect(screen.queryByRole("row", { name: /blog\.example\.com/ })).toBeNull());

    // Ingress panel still includes web-3 from blog.example.com and web-1's 2 of 2 count.
    const ingressPanel = screen.getByRole("region", { name: "Ingress" });
    expect(within(ingressPanel).getByText("3 of 3 serving")).toBeVisible();
    expect(within(ingressPanel).getByRole("link", { name: "web-3" })).toBeVisible();
  });

  it("shows an error with Try again when reading fleet traffic fails, and recovers on retry (M3)", async () => {
    const user = userEvent.setup();
    let fail = true;
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
        { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.5 },
      ],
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
      {
        domains: {
          listTrafficPaths: () => {
            if (fail) throw new ConnectError("agent unavailable", Code.Unavailable);
            return { paths: [path] };
          },
        },
      },
    );

    const ingressPanel = await screen.findByRole("region", { name: "Ingress" });
    await within(ingressPanel).findByText("Could not read fleet traffic.");
    fail = false;
    await user.click(within(ingressPanel).getByRole("button", { name: "Try again" }));
    await within(ingressPanel).findByText("2 of 2 serving");
  });

  it("offers Serve from every server for No ingress server, and works on a phone (L5)", async () => {
    const user = userEvent.setup();
    let plannedFleet = "";
    const change = create(ChangeSchema, {
      id: "chg_fleet",
      state: ChangeState.PLANNED,
      plan: {
        summary: { change: 1 },
        resources: [{ id: "rte_empty", resource: { kind: "route", name: "empty" }, action: PlanAction.UPDATE }],
      },
    });
    const emptyPath = create(TrafficPathSchema, {
      domain: "empty.example.com",
      environmentId: ENV,
      mesh: true,
    });
    const { unmount } = renderDomains(
      [web1, web2],
      [aFleetDomain("empty.example.com", [{ id: "srv_1", name: "web-1" }])],
      { "empty.example.com": emptyPath },
      {
        domains: {
          planFleetDomain: (req) => {
            plannedFleet = req.domain;
            return { change };
          },
        },
      },
    );
    const row = await screen.findByRole("row", { name: /empty\.example\.com/ });
    await within(row).findByText("No ingress server");
    await user.click(within(row).getByRole("button", { name: "Serve from every server" }));
    expect(plannedFleet).toBe("empty.example.com");
    unmount();

    onPhone();
    const livePath = create(TrafficPathSchema, {
      domain: "mobile.example.com",
      environmentId: ENV,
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

  it("overlays live WatchServers Down state immediately on rows and Ingress panel and refetches once on change (N1, N4)", async () => {
    let failRefresh = false;
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 0.5 },
        { serverId: "srv_2", serverName: "web-2", healthy: true, share: 0.5 },
      ],
    });
    const listPaths = vi.fn(() => {
      if (failRefresh) throw new ConnectError("temporary outage", Code.Unavailable);
      return { paths: [path] };
    });

    const { watch } = renderDomains(
      [web1, web2],
      [
        aFleetDomain("shop.example.com", [
          { id: "srv_1", name: "web-1" },
          { id: "srv_2", name: "web-2" },
        ]),
      ],
      { "shop.example.com": path },
      { domains: { listTrafficPaths: listPaths } },
    );

    const row = await screen.findByRole("row", { name: /shop\.example\.com/ });
    await within(row).findByText("2 of 2 serving");
    const ingressPanel = screen.getByRole("region", { name: "Ingress" });
    expect(within(ingressPanel).getByText("2 of 2 serving")).toBeVisible();
    expect(listPaths).toHaveBeenCalledTimes(1);

    // Push web-2 as UNREACHABLE through WatchServers while listTrafficPaths fails on refresh (tests both N1 overlay and N4 stale banner above rows).
    failRefresh = true;
    const down2 = aServer({
      id: "srv_2",
      name: "web-2",
      connection: Connection.UNREACHABLE,
      lastSeenTime: timestampFromDate(new Date(Date.now() - 2 * 60_000)),
    });
    watch.push(changed(down2));

    // N1: live overlay flips both row and Ingress panel immediately to 1 of 2 serving with Down and restart fix.
    await within(row).findByText("1 of 2 serving");
    expect(within(row).getByText(/Down · Last heard/)).toBeVisible();
    expect(within(row).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    expect(within(ingressPanel).getByText("1 of 2 serving")).toBeVisible();
    expect(within(ingressPanel).getByText("1 of 2 serving").closest(".dw-status")).toHaveClass("dw-tone-warning");
    expect(within(ingressPanel).getByRole("button", { name: "Copy the restart command" })).toBeVisible();

    // Debounced refetch runs once after server state changes; since refresh failed, N4 shows the stale notice above the list too.
    await waitFor(() => expect(listPaths).toHaveBeenCalledTimes(2), { timeout: 2_000 });
    expect(
      await screen.findAllByText("Could not refresh fleet traffic. These states may be out of date."),
    ).toHaveLength(2);
  });

  it("names Hetzner DNS on a fleet domain row when published through Hetzner", async () => {
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const path = create(TrafficPathSchema, {
      domain: "fleet.example.com",
      environmentId: ENV,
      mesh: true,
      entry: {
        provider: "hetzner",
        providerKind: "hetzner",
        zone: "example.com",
        ttl: 60,
        records: [{ type: "A", address: "203.0.113.10", serverId: "srv_1", serverName: "hz-1" }],
      },
      ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true, share: 1 }],
    });
    renderDomains([hz1, hz2], [aFleetDomain("fleet.example.com", [{ id: "srv_1", name: "hz-1" }])], {
      "fleet.example.com": path,
    });
    const row = await screen.findByRole("row", { name: /fleet\.example\.com/ });
    expect(await within(row).findByText("Hetzner DNS")).toBeVisible();
  });

  // M2: When two connected DNS providers hold the domain's zone, clicking
  // "Serve from every server" opens a provider picker and passes dnsProvider.
  it("opens a provider picker on Serve from every server when two providers hold the zone (M2)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const planned = vi.fn((_req: unknown) => ({
      change: create(ChangeSchema, {
        id: "chg_fleet",
        summary: "Serve app.example.com from every server",
        state: ChangeState.PLANNED,
      }),
    }));
    const singleDomain = create(DomainSchema, {
      name: "app.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [{ name: "app", service: "web", port: 8080 }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const cf = create(DnsProviderInfoSchema, {
      id: "dnp_cf",
      name: "cloudflare",
      provider: "cloudflare",
      zones: ["example.com"],
    });
    const hz = create(DnsProviderInfoSchema, {
      id: "dnp_hz",
      name: "hetzner",
      provider: "hetzner",
      zones: ["example.com"],
    });

    renderDomains(
      [hz1, hz2],
      [singleDomain],
      {},
      {
        domains: {
          listDnsProviders: () => ({ providers: [cf, hz] }),
          planFleetDomain: planned,
        },
      },
    );

    const row = await screen.findByRole("row", { name: /app\.example\.com/ });
    await user.click(within(row).getByRole("button", { name: /Actions for app\.example\.com/ }));
    await user.click(await screen.findByRole("menuitem", { name: "Serve from every server" }));

    const picker = await screen.findByRole("dialog", { name: "Choose DNS provider" });
    await user.click(within(picker).getByRole("button", { name: /Use Hetzner DNS \(hetzner\)/ }));
    await waitFor(() => expect(planned).toHaveBeenCalled());
    expect(planned.mock.calls[0]?.[0]).toMatchObject({
      domain: "app.example.com",
      fleet: true,
      dnsProvider: "hetzner",
    });
  });

  // C10: Do not open the fleet provider picker when only one overlapping DNS
  // connection serves the route's project, or when the route explicitly uses
  // ROUTE_WAY_FRONT.
  it("skips the fleet provider picker when out-of-project connections don't tie or route is explicit FRONT (C10)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const planned = vi.fn((_req: unknown) => ({
      change: create(ChangeSchema, {
        id: "chg_fleet",
        summary: "Serve domain from every server",
        state: ChangeState.PLANNED,
      }),
    }));
    const scopedDomain = create(DomainSchema, {
      name: "scoped.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [{ id: "rte_scoped", name: "scoped", service: "web", port: 8080 }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const frontDomain = create(DomainSchema, {
      name: "front.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [{ id: "rte_front", name: "front", service: "web", port: 8080, publish: { way: RouteWay.FRONT } }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const noIngressDomain = create(DomainSchema, {
      name: "noingress.example.com",
      environmentId: ENV,
      fleet: true,
      routes: [{ id: "rte_noingress", name: "noingress", service: "web", port: 8080 }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const noIngressPath = create(TrafficPathSchema, {
      domain: "noingress.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [],
      awaiting: [],
    });
    const cfOther = create(DnsProviderInfoSchema, {
      id: "dnp_cf",
      name: "cloudflare",
      provider: "cloudflare",
      zones: ["example.com"],
      projects: ["prj_other"],
    });
    const hzMine = create(DnsProviderInfoSchema, {
      id: "dnp_hz",
      name: "hetzner",
      provider: "hetzner",
      zones: ["example.com"],
      projects: ["prj_mine"],
    });

    renderDomains(
      [hz1, hz2],
      [scopedDomain, frontDomain, noIngressDomain],
      { "noingress.example.com": noIngressPath },
      {
        resources: {
          listResources: ({ kind }) => ({
            resources:
              kind === "environment"
                ? [
                    create(ResourceSchema, {
                      id: ENV,
                      resource: { kind: "environment", scope: "prj_mine", name: "production" },
                    }),
                  ]
                : kind === "project"
                  ? [
                      create(ResourceSchema, {
                        id: "prj_mine",
                        resource: { kind: "project", scope: "org_1", name: "mine" },
                      }),
                    ]
                  : [],
          }),
        },
        domains: {
          listDnsProviders: (req) => ({
            providers: req.projectId
              ? [cfOther, hzMine].filter((p) => p.projects.includes(req.projectId))
              : [cfOther, hzMine],
          }),
          planFleetDomain: planned,
        },
      },
    );

    // 1. Out-of-project Cloudflare connection does not cause a tie for scoped.example.com.
    const scopedRow = await screen.findByRole("row", { name: /scoped\.example\.com/ });
    await user.click(within(scopedRow).getByRole("button", { name: /Actions for scoped\.example\.com/ }));
    await user.click(await screen.findByRole("menuitem", { name: "Serve from every server" }));
    await waitFor(() => expect(planned).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole("dialog", { name: "Choose DNS provider" })).not.toBeInTheDocument();
    expect(planned.mock.calls[0]?.[0]).toMatchObject({ domain: "scoped.example.com", fleet: true });
    await user.keyboard("{Escape}");

    // 2. Explicit ROUTE_WAY_FRONT skips the picker even when two connections exist.
    const frontRow = await screen.findByRole("row", { name: /front\.example\.com/ });
    await user.click(within(frontRow).getByRole("button", { name: /Actions for front\.example\.com/ }));
    await user.click(await screen.findByRole("menuitem", { name: "Serve from every server" }));
    await waitFor(() => expect(planned).toHaveBeenCalledTimes(2));
    expect(screen.queryByRole("dialog", { name: "Choose DNS provider" })).not.toBeInTheDocument();
    expect(planned.mock.calls[1]?.[0]).toMatchObject({ domain: "front.example.com", fleet: true });
    await user.keyboard("{Escape}");

    // 3. FleetServingRow's inline Serve from every server button also uses project-scoped candidates.
    const noIngressRow = await screen.findByRole("row", { name: /noingress\.example\.com/ });
    await user.click(within(noIngressRow).getByRole("button", { name: "Serve from every server" }));
    await waitFor(() => expect(planned).toHaveBeenCalledTimes(3));
    expect(screen.queryByRole("dialog", { name: "Choose DNS provider" })).not.toBeInTheDocument();
    expect(planned.mock.calls[2]?.[0]).toMatchObject({ domain: "noingress.example.com", fleet: true });
  });

  // D9: Serve from every server waits for the project-scoped provider lookup
  // instead of firing an unchosen plan, and offers Try again when the lookup fails.
  it("waits for project-scoped provider lookup and offers retry on failure (D9)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const planned = vi.fn((_req: unknown) => ({
      change: create(ChangeSchema, {
        id: "chg_d9",
        summary: "Serve d9.example.com from every server",
        state: ChangeState.PLANNED,
      }),
    }));
    const d9Domain = create(DomainSchema, {
      name: "d9.example.com",
      environmentId: ENV,
      fleet: true,
      routes: [{ id: "rte_d9", name: "d9", service: "web", port: 8080 }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const d9Path = create(TrafficPathSchema, {
      domain: "d9.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [],
      awaiting: [],
    });
    const cf = create(DnsProviderInfoSchema, {
      id: "dnp_cf",
      name: "cloudflare",
      provider: "cloudflare",
      zones: ["example.com"],
      projects: ["prj_mine"],
    });
    const hz = create(DnsProviderInfoSchema, {
      id: "dnp_hz",
      name: "hetzner",
      provider: "hetzner",
      zones: ["example.com"],
      projects: ["prj_mine"],
    });

    let call = 0;
    let releaseSecond!: () => void;
    const secondGate = new Promise<void>((resolve) => {
      releaseSecond = resolve;
    });
    renderDomains(
      [hz1, hz2],
      [d9Domain],
      { "d9.example.com": d9Path },
      {
        resources: {
          listResources: ({ kind }) => ({
            resources:
              kind === "environment"
                ? [
                    create(ResourceSchema, {
                      id: ENV,
                      resource: { kind: "environment", scope: "prj_mine", name: "production" },
                    }),
                  ]
                : kind === "project"
                  ? [
                      create(ResourceSchema, {
                        id: "prj_mine",
                        resource: { kind: "project", scope: "org_1", name: "mine" },
                      }),
                    ]
                  : [],
          }),
        },
        domains: {
          listDnsProviders: async (req) => {
            if (!req.projectId) return { providers: [cf, hz] };
            call++;
            if (call === 1) {
              throw new ConnectError("temporary network glitch", Code.Unavailable);
            }
            await secondGate;
            return { providers: [cf, hz] };
          },
          planFleetDomain: planned,
        },
      },
    );

    const row = await screen.findByRole("row", { name: /d9\.example\.com/ });
    await user.click(within(row).getByRole("button", { name: "Serve from every server" }));

    // 1. Lookup failed: picker sheet shows error and Try again; planFleetDomain was NOT called.
    const dialog = await screen.findByRole("dialog", { name: "Choose DNS provider" });
    expect(within(dialog).getByText(/Couldn't check which DNS providers serve d9\.example\.com/)).toBeVisible();
    expect(planned).not.toHaveBeenCalled();

    // 2. Click Try again: lookup stays pending until secondGate resolves; planFleetDomain STILL not called.
    await user.click(within(dialog).getByRole("button", { name: "Try again" }));
    expect(planned).not.toHaveBeenCalled();
    releaseSecond();

    // 3. Once scoped providers arrive, the tie picker renders and picking Hetzner plans with dnsProvider.
    const hzBtn = await within(dialog).findByRole("button", { name: /Use Hetzner DNS \(hetzner\)/ });
    await user.click(hzBtn);
    await waitFor(() => expect(planned).toHaveBeenCalledTimes(1));
    expect(planned.mock.calls[0]?.[0]).toMatchObject({
      domain: "d9.example.com",
      fleet: true,
      dnsProvider: "hetzner",
    });
  });

  // D9: Paginate environments across nextPageToken when resolving project scope,
  // and raise a retryable error rather than querying unscoped providers when
  // the environment's scope is missing.
  it("paginates environments for project-scoped lookup and rejects missing scope with retry (D9)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const planned = vi.fn((_req: unknown) => ({
      change: create(ChangeSchema, {
        id: "chg_paged",
        summary: "Serve paged.example.com from every server",
        state: ChangeState.PLANNED,
      }),
    }));
    const otherEnv = "env_on_page_2";
    const pagedDomain = create(DomainSchema, {
      name: "paged.example.com",
      environmentId: otherEnv,
      fleet: true,
      routes: [{ id: "rte_paged", name: "paged", service: "web", port: 8080 }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const pagedPath = create(TrafficPathSchema, {
      domain: "paged.example.com",
      environmentId: otherEnv,
      mesh: true,
      ingress: [],
    });
    const outOfProjectCF = create(DnsProviderInfoSchema, {
      id: "dnp_other_cf",
      name: "other-cf",
      provider: "cloudflare",
      zones: ["example.com"],
      projects: ["prj_other"],
    });
    const outOfProjectHZ = create(DnsProviderInfoSchema, {
      id: "dnp_other_hz",
      name: "other-hz",
      provider: "hetzner",
      zones: ["example.com"],
      projects: ["prj_other"],
    });
    const inProjectHZ = create(DnsProviderInfoSchema, {
      id: "dnp_mine_hz",
      name: "mine-hz",
      provider: "hetzner",
      zones: ["example.com"],
      projects: ["prj_page2"],
    });

    let includePage2 = false;
    const listDnsProviders = vi.fn((req: { projectId?: string }) => {
      if (!req.projectId) {
        return { providers: [outOfProjectCF, outOfProjectHZ, inProjectHZ] };
      }
      if (req.projectId === "prj_page2") {
        return { providers: [inProjectHZ] };
      }
      return { providers: [] };
    });

    renderDomains(
      [hz1, hz2],
      [pagedDomain],
      { "paged.example.com": pagedPath },
      {
        resources: {
          listResources: ({ kind, pageToken }) => {
            if (kind === "environment") {
              if (!pageToken) {
                return {
                  resources: [
                    create(ResourceSchema, {
                      id: "env_unrelated",
                      resource: { kind: "environment", scope: "prj_other", name: "staging" },
                    }),
                  ],
                  nextPageToken: includePage2 ? "tok_page_2" : "",
                };
              }
              if (pageToken === "tok_page_2" && includePage2) {
                return {
                  resources: [
                    create(ResourceSchema, {
                      id: otherEnv,
                      resource: { kind: "environment", scope: "prj_page2", name: "production" },
                    }),
                  ],
                  nextPageToken: "",
                };
              }
            }
            return { resources: [] };
          },
        },
        domains: {
          listDnsProviders,
          planFleetDomain: planned,
        },
      },
    );

    const row = await screen.findByRole("row", { name: /paged\.example\.com/ });
    listDnsProviders.mockClear();
    await user.click(within(row).getByRole("button", { name: "Serve from every server" }));

    // 1. Missing environment scope raises a retryable error and NEVER queries unscoped providers.
    const dialog = await screen.findByRole("dialog", { name: "Choose DNS provider" });
    expect(
      within(dialog).getByText("Couldn't determine which project owns paged.example.com. Try again."),
    ).toBeVisible();
    expect(listDnsProviders).not.toHaveBeenCalled();
    expect(planned).not.toHaveBeenCalled();

    // 2. Retry finds the environment on page 2 via nextPageToken, queries only
    // projectId="prj_page2" (single match, no false tie from prj_other), and opens the plan.
    includePage2 = true;
    await user.click(within(dialog).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(planned).toHaveBeenCalledTimes(1));
    expect(listDnsProviders).toHaveBeenCalledTimes(1);
    expect(listDnsProviders.mock.calls[0]?.[0]).toMatchObject({ projectId: "prj_page2" });
  });

  // E5 & #1156: Live provider move refusal localizes from its stable code and
  // structured domain/provider metadata in both English and zh-CN, with its docs link.
  it.each([
    {
      locale: "en" as const,
      actionLabel: "Serve from every server",
      menuLabel: /Actions for live\.example\.com/,
      wantBody:
        "live.example.com already has DNS records at Cloudflare. Open Traffic path to move it to Hetzner following public DNS delegation instead of replacing its provider directly.",
      wantLink: "Open Traffic path",
    },
    {
      locale: "zh-CN" as const,
      actionLabel: "从所有服务器提供",
      menuLabel: /live\.example\.com 的操作/,
      wantBody:
        "live.example.com 在 Cloudflare 已有 DNS 记录。请打开流量路径按公开 DNS 委派迁移至 Hetzner，不要直接替换提供商。",
      wantLink: "打开流量路径",
    },
  ])(
    "localizes the #1156 refusal from structured metadata in $locale (E5)",
    async ({ locale, actionLabel, menuLabel, wantBody, wantLink }) => {
      await activateLocale(locale);
      try {
        const user = userEvent.setup();
        const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
        const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
        const liveDomain = create(DomainSchema, {
          name: "live.example.com",
          environmentId: ENV,
          fleet: false,
          routes: [{ id: "rte_live", name: "live", service: "web", port: 8080 }],
          servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
        });

        renderDomains(
          [hz1, hz2],
          [liveDomain],
          {},
          {
            domains: {
              listDnsProviders: () => ({ providers: [] }),
              planFleetDomain: () => {
                throw new ConnectError("RAW_ENGLISH_SERVER_MESSAGE_SHOULD_NOT_SHOW", Code.FailedPrecondition, {
                  "dockwell-error": "dns_provider_move_unsupported",
                  "dockwell-domain": "live.example.com",
                  "dockwell-from-provider": "cloudflare",
                  "dockwell-from-provider-kind": "cloudflare",
                  "dockwell-to-provider": "hetzner",
                  "dockwell-to-provider-kind": "hetzner",
                });
              },
            },
          },
        );

        const row = await screen.findByRole("row", { name: /live\.example\.com/ });
        await user.click(within(row).getByRole("button", { name: menuLabel }));
        await user.click(await screen.findByRole("menuitem", { name: actionLabel }));

        // A domain served from one server moves its DNS provider from Traffic path too (ADR 0138, part b).
        const link = await screen.findByRole("link", { name: wantLink });
        expect(link).toHaveAttribute("href", "/domains?traffic=live.example.com");
        expect(screen.getByText(wantBody)).toBeVisible();
        expect(screen.queryByText(/RAW_ENGLISH_SERVER_MESSAGE_SHOULD_NOT_SHOW/)).toBeNull();
      } finally {
        await activateLocale("en");
      }
    },
  );

  // ADR 0138, section 8, part b: a domain served from one server has a traffic path while
  // Dockwell publishes it at a DNS provider, so its DNS can move; one published by hand has none.
  it.each([
    {
      name: "published at a DNS provider",
      publish: { provider: "cloudflare", way: RouteWay.OWN_HTTPS },
      offered: true,
    },
    { name: "published by hand", publish: { way: RouteWay.FRONT }, offered: false },
  ])("offers Traffic path for a single-server domain $name", async ({ publish, offered }) => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const one = create(DomainSchema, {
      name: "one.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [{ id: "rte_one", name: "one", service: "web", port: 8080, publish }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    renderDomains([hz1, hz2], [one], {}, { domains: { listDnsProviders: () => ({ providers: [] }) } });
    const row = await screen.findByRole("row", { name: /one\.example\.com/ });
    await user.click(within(row).getByRole("button", { name: /Actions for one\.example\.com/ }));
    const item = await screen.findByRole("menuitem", { name: "Serve from every server" });
    expect(item).toBeVisible();
    if (offered) expect(screen.getByRole("menuitem", { name: "Traffic path" })).toBeVisible();
    else expect(screen.queryByRole("menuitem", { name: "Traffic path" })).toBeNull();
  });

  // F3: Same-connection cross-zone refusal never renders the self-contradictory
  // "at Hetzner. Moving them to Hetzner" message.
  it("renders distinct zone-change wording when fromProvider and toProvider match (F3)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const liveDomain = create(DomainSchema, {
      name: "sameconn.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [{ id: "rte_sameconn", name: "sameconn", service: "web", port: 8080 }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });

    renderDomains(
      [hz1, hz2],
      [liveDomain],
      {},
      {
        domains: {
          listDnsProviders: () => ({ providers: [] }),
          planFleetDomain: () => {
            throw new ConnectError("raw", Code.FailedPrecondition, {
              "dockwell-error": "dns_provider_move_unsupported",
              "dockwell-domain": "sameconn.example.com",
              "dockwell-from-provider": "hz",
              "dockwell-from-provider-kind": "hetzner",
              "dockwell-to-provider": "hz",
              "dockwell-to-provider-kind": "hetzner",
            });
          },
        },
      },
    );

    const row = await screen.findByRole("row", { name: /sameconn\.example\.com/ });
    await user.click(within(row).getByRole("button", { name: /Actions for sameconn\.example\.com/ }));
    await user.click(await screen.findByRole("menuitem", { name: "Serve from every server" }));

    expect(
      await screen.findByText(
        "sameconn.example.com already has DNS records in another zone at Hetzner (hz). Moving them to a different zone could leave the name with no answer, so Dockwell doesn't move a domain between DNS zones yet.",
      ),
    ).toBeVisible();
    expect(screen.queryByText(/at Hetzner\. Moving them to Hetzner/)).toBeNull();
  });

  // ADR 0138: When public delegation identifies a single overlapping provider,
  // ListDnsProviders returns delegatedProvider and the fleet picker is skipped.
  it("skips the provider picker when public delegation identifies the provider (ADR 0138)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const unpublished = create(DomainSchema, {
      name: "delegated.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [{ id: "rte_del", name: "del", service: "web", port: 8080 }],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const listDnsProviders = vi.fn(() => ({
      providers: [
        create(DnsProviderInfoSchema, {
          id: "dnp_cf",
          name: "cloudflare",
          provider: "cloudflare",
          zones: ["example.com"],
          everyProject: true,
        }),
        create(DnsProviderInfoSchema, {
          id: "dnp_hz",
          name: "hetzner",
          provider: "hetzner",
          zones: ["example.com"],
          everyProject: true,
        }),
      ],
      delegatedProvider: "hetzner",
    }));
    const planFleetDomain = vi.fn(() => ({
      change: create(ChangeSchema, {
        id: "chg_del_auto",
        summary: "Serve delegated.example.com from every server",
        state: ChangeState.PLANNED,
        plan: { fingerprint: "fp_del" },
      }),
    }));
    renderDomains(
      [hz1, hz2],
      [unpublished],
      {},
      {
        domains: { listDnsProviders, planFleetDomain },
      },
    );

    const row = await screen.findByRole("row", { name: /delegated\.example\.com/ });
    await user.click(within(row).getByRole("button", { name: /Actions for delegated\.example\.com/ }));
    await user.click(await screen.findByRole("menuitem", { name: "Serve from every server" }));

    await waitFor(() => {
      expect(listDnsProviders).toHaveBeenCalledWith(
        expect.objectContaining({ domain: "delegated.example.com" }),
        expect.anything(),
      );
      expect(planFleetDomain).toHaveBeenCalledWith(
        expect.objectContaining({ domain: "delegated.example.com", fleet: true, dnsProvider: "hetzner" }),
        expect.anything(),
      );
    });
    expect(screen.queryByRole("dialog", { name: "Choose DNS provider" })).not.toBeInTheDocument();
  });

  // D11 & D18: Fleet direct-overwrite refusal offers Open Traffic path (linking
  // to /domains?traffic=<domain>), and same_nameservers explains identical NS.
  it("offers Open Traffic path for fleet direct-overwrite refusal and distinct copy for same_nameservers (D11)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const fleetDom = create(DomainSchema, {
      name: "fleet.example.com",
      environmentId: ENV,
      fleet: true,
      routes: [{ id: "rte_fl", name: "fl", service: "web", port: 8080 }],
      servers: [
        create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" }),
        create(DomainServerSchema, { serverId: "srv_2", serverName: "hz-2" }),
      ],
    });
    renderDomains(
      [hz1, hz2],
      [fleetDom],
      {},
      {
        domains: {
          planFleetDomain: () => {
            throw new ConnectError("raw", Code.FailedPrecondition, {
              "dockwell-error": "dns_provider_move_unsupported",
              "dockwell-domain": "fleet.example.com",
              "dockwell-from-provider": "cloudflare",
              "dockwell-from-provider-kind": "cloudflare",
              "dockwell-to-provider": "hetzner",
              "dockwell-to-provider-kind": "hetzner",
              "dockwell-fleet": "true",
            });
          },
        },
      },
    );
    const row = await screen.findByRole("row", { name: /fleet\.example\.com/ });
    await user.click(within(row).getByRole("button", { name: /Actions for fleet\.example\.com/ }));
    await user.click(await screen.findByRole("menuitem", { name: "Serve from one server" }));

    expect(
      await screen.findByText(
        "fleet.example.com already has DNS records at Cloudflare. Open Traffic path to move it to Hetzner following public DNS delegation instead of replacing its provider directly.",
      ),
    ).toBeVisible();
    const link = screen.getByRole("link", { name: "Open Traffic path" });
    expect(link).toHaveAttribute("href", "/domains?traffic=fleet.example.com");
  });

  it("shows a compact move summary in the Domains list while a DNS provider move is active", async () => {
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const moving = aFleetDomain("moving.example.com", [
      { id: "srv_1", name: "hz-1" },
      { id: "srv_2", name: "hz-2" },
    ]);
    const sameKind = aFleetDomain("samekind.example.com", [
      { id: "srv_1", name: "hz-1" },
      { id: "srv_2", name: "hz-2" },
    ]);
    const path = create(TrafficPathSchema, {
      domain: "moving.example.com",
      mesh: true,
      balancing: TrafficBalancing.LEAST_CONNECTIONS,
      entry: {
        provider: "cloudflare",
        providerKind: "cloudflare",
        zone: "example.com",
        records: [{ type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "hz-1" }],
      },
      dnsMove: {
        phase: DnsMovePhase.DUAL_PUBLISHED,
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
      },
      ingress: [
        { serverId: "srv_1", serverName: "hz-1", healthy: true },
        { serverId: "srv_2", serverName: "hz-2", healthy: true },
      ],
    });
    const sameKindPath = create(TrafficPathSchema, {
      domain: "samekind.example.com",
      mesh: true,
      balancing: TrafficBalancing.LEAST_CONNECTIONS,
      entry: {
        provider: "cf-1",
        providerKind: "cloudflare",
        zone: "example.com",
        records: [{ type: "A", address: "192.0.2.1", serverId: "srv_1", serverName: "hz-1" }],
      },
      dnsMove: {
        phase: DnsMovePhase.DUAL_PUBLISHED,
        fromProvider: "cf-1",
        fromProviderKind: "cloudflare",
        toProvider: "cf-2",
        toProviderKind: "cloudflare",
      },
      ingress: [
        { serverId: "srv_1", serverName: "hz-1", healthy: true },
        { serverId: "srv_2", serverName: "hz-2", healthy: true },
      ],
    });
    renderDomains([hz1, hz2], [moving, sameKind], {
      "moving.example.com": path,
      "samekind.example.com": sameKindPath,
    });
    const row = await screen.findByRole("row", { name: /moving\.example\.com/ });
    expect(await within(row).findByText("Moving to Hetzner")).toBeVisible();
    const row2 = await screen.findByRole("row", { name: /samekind\.example\.com/ });
    expect(await within(row2).findByText("Moving to Cloudflare (cf-2)")).toBeVisible();
  });

  // B6 & B7: single-server domains with an active DNS move (including an
  // interrupted release whose stored route is already FRONT) show their move
  // summary and Traffic path action on the Domains row, without appearing in
  // the fleet Ingress side panel.
  it("shows single-server move summaries and Traffic path on interrupted releases without polluting Ingress (B6, B7)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const movingSingle = create(DomainSchema, {
      name: "single-move.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [
        {
          id: "rte_sm",
          name: "single-move",
          service: "web",
          port: 8080,
          publish: { way: RouteWay.OWN_HTTPS, provider: "cloudflare" },
        },
      ],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const releasingSingle = create(DomainSchema, {
      name: "single-release.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [
        {
          id: "rte_sr",
          name: "single-release",
          service: "web",
          port: 8080,
          publish: { way: RouteWay.FRONT },
        },
      ],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const movingPath = create(TrafficPathSchema, {
      domain: "single-move.example.com",
      oneServer: true,
      dnsMove: {
        phase: DnsMovePhase.DUAL_PUBLISHED,
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
      },
      ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
    });
    const releasingPath = create(TrafficPathSchema, {
      domain: "single-release.example.com",
      oneServer: true,
      dnsMove: {
        phase: DnsMovePhase.RELEASING,
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
      },
      ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
    });

    renderDomains([hz1], [movingSingle, releasingSingle], {
      "single-move.example.com": movingPath,
      "single-release.example.com": releasingPath,
    });

    const moveRow = await screen.findByRole("row", { name: /single-move\.example\.com/ });
    expect(await within(moveRow).findByText("Moving to Hetzner")).toBeVisible();
    const releaseRow = await screen.findByRole("row", { name: /single-release\.example\.com/ });
    expect(await within(releaseRow).findByText("Releasing DNS management")).toBeVisible();
    await user.click(within(releaseRow).getByRole("button", { name: /Actions for single-release\.example\.com/ }));
    expect(await screen.findByRole("menuitem", { name: "Traffic path" })).toBeVisible();
    // Single-server domains must not populate the fleet Ingress side panel.
    expect(screen.queryByRole("heading", { name: "Ingress" })).toBeNull();
  });

  // Part (c): Domains shows an active zone move batch once above the list with
  // all visible members, copyable nameservers shown once, and batch actions.
  it("shows one zone move batch panel with members, nameservers once, and batch actions (part c)", async () => {
    const user = userEvent.setup();
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const fleetDom = aFleetDomain("app.example.com", [
      { id: "srv_1", name: "hz-1" },
      { id: "srv_2", name: "hz-2" },
    ]);
    const singleDom = create(DomainSchema, {
      name: "api.example.com",
      environmentId: ENV,
      fleet: false,
      routes: [
        {
          id: "rte_api",
          name: "api",
          service: "web",
          port: 8080,
          publish: { way: RouteWay.OWN_HTTPS, provider: "cloudflare" },
        },
      ],
      servers: [create(DomainServerSchema, { serverId: "srv_1", serverName: "hz-1" })],
    });
    const batch = create(TrafficDnsMoveBatchSchema, {
      id: "dmb_example",
      zone: "example.com",
      fromProvider: "cloudflare",
      fromProviderKind: "cloudflare",
      toProvider: "hetzner",
      toProviderKind: "hetzner",
      phase: DnsMovePhase.DUAL_PUBLISHED,
      canCancel: true,
      canAct: true,
      expectedNameservers: ["hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"],
      members: [
        { domain: "api.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, oneServer: true, canCancel: true },
        { domain: "app.example.com", phase: DnsMovePhase.DUAL_PUBLISHED, canCancel: true },
      ],
    });
    const appPath = create(TrafficPathSchema, {
      domain: "app.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "hz-1", healthy: true },
        { serverId: "srv_2", serverName: "hz-2", healthy: true },
      ],
      dnsMove: {
        phase: DnsMovePhase.DUAL_PUBLISHED,
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
        expectedNameservers: batch.expectedNameservers,
        batch,
      },
    });
    const apiPath = create(TrafficPathSchema, {
      domain: "api.example.com",
      environmentId: ENV,
      oneServer: true,
      ingress: [{ serverId: "srv_1", serverName: "hz-1", healthy: true }],
      dnsMove: {
        phase: DnsMovePhase.DUAL_PUBLISHED,
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
        expectedNameservers: batch.expectedNameservers,
        batch,
      },
    });
    const planned = vi.fn(() => ({
      change: create(ChangeSchema, {
        id: "chg_batch_cancel",
        summary: "Cancel moving example.com (2 domains) DNS to Hetzner",
        state: ChangeState.PLANNED,
      }),
    }));

    renderDomains(
      [hz1, hz2],
      [fleetDom, singleDom],
      { "app.example.com": appPath, "api.example.com": apiPath },
      {
        domains: {
          listTrafficPaths: () => ({ paths: [appPath, apiPath], moveBatches: [batch] }),
          planDnsProviderMove: planned,
        },
      },
    );

    const heading = await screen.findByRole("heading", { name: "Moving example.com to Hetzner" });
    expect(heading).toBeVisible();
    expect(screen.getByText("Waiting for delegation")).toBeVisible();
    // Each dual-published member's "Records live" badge uses the healthy live circle.
    const liveBadges = screen.getAllByText("Records live");
    expect(liveBadges).toHaveLength(2);
    for (const badge of liveBadges) {
      expect(badge.closest(".dw-status")).toHaveClass("dw-tone-healthy");
    }
    // Nameservers copy button appears once for the whole batch.
    expect(screen.getAllByRole("button", { name: "Copy nameservers" })).toHaveLength(1);
    expect(screen.getByText("hydrogen.ns.hetzner.com")).toBeVisible();
    // Both rows summarize the zone move without repeating nameservers.
    const appRow = await screen.findByRole("row", { name: /app\.example\.com/ });
    expect(within(appRow).getByText("Moving zone example.com to Hetzner")).toBeVisible();
    const apiRow = await screen.findByRole("row", { name: /api\.example\.com/ });
    expect(within(apiRow).getByText("Moving zone example.com to Hetzner")).toBeVisible();
    // Clicking Cancel move inside the batch card's More menu sends zoneBatch: true and batchId.
    await user.click(screen.getByRole("button", { name: "More actions for example.com move" }));
    await user.click(await screen.findByRole("menuitem", { name: "Cancel move" }));
    await waitFor(() => expect(planned).toHaveBeenCalledTimes(1));
    expect(planned).toHaveBeenCalledWith(
      expect.objectContaining({
        action: DnsProviderMoveAction.CANCEL,
        zoneBatch: true,
        batchId: "dmb_example",
      }),
      expect.anything(),
    );
    await user.keyboard("{Escape}");

    // Z4: Domains batch card offers zone-wide release inside the More menu with its own words.
    await user.click(screen.getByRole("button", { name: "More actions for example.com move" }));
    await user.click(await screen.findByRole("menuitem", { name: "Release DNS management for example.com" }));
    await waitFor(() => expect(planned).toHaveBeenCalledTimes(2));
    expect(planned).toHaveBeenLastCalledWith(
      expect.objectContaining({
        action: DnsProviderMoveAction.RELEASE,
        zoneBatch: true,
        batchId: "dmb_example",
      }),
      expect.anything(),
    );
  });

  it("shows shared wildcard certificate renewal and hidden counts on the Domains zone batch card (d2)", async () => {
    const hz1 = aServer({ id: "srv_1", name: "hz-1", connection: Connection.CONNECTED });
    const hz2 = aServer({ id: "srv_2", name: "hz-2", connection: Connection.CONNECTED });
    const fleetDom = aFleetDomain("app.example.com", [
      { id: "srv_1", name: "hz-1" },
      { id: "srv_2", name: "hz-2" },
    ]);
    const batch = create(TrafficDnsMoveBatchSchema, {
      id: "dmb_wild_card",
      zone: "example.com",
      fromProvider: "cloudflare",
      fromProviderKind: "cloudflare",
      toProvider: "hetzner",
      toProviderKind: "hetzner",
      phase: DnsMovePhase.VERIFIED,
      canAct: true,
      canFinish: false,
      members: [{ domain: "app.example.com", phase: DnsMovePhase.VERIFIED, canFinish: false }],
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
        {
          name: "broken-wild",
          domains: ["*.staging.example.com"],
          renewal: {
            provider: "hetzner",
            providerKind: "hetzner",
            handedOff: true,
            reason: TrafficDnsMoveRenewal_Reason.DESTINATION_UNAVAILABLE,
            certificateName: "broken-wild",
            certificateDomains: ["*.staging.example.com"],
          },
        },
      ],
      hiddenCertificates: 1,
    });
    const appPath = create(TrafficPathSchema, {
      domain: "app.example.com",
      environmentId: ENV,
      mesh: true,
      ingress: [
        { serverId: "srv_1", serverName: "hz-1", healthy: true },
        { serverId: "srv_2", serverName: "hz-2", healthy: true },
      ],
      dnsMove: {
        phase: DnsMovePhase.VERIFIED,
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
        batch,
      },
    });

    renderDomains(
      [hz1, hz2],
      [fleetDom],
      { "app.example.com": appPath },
      {
        domains: {
          listTrafficPaths: () => ({ paths: [appPath], moveBatches: [batch] }),
        },
      },
    );

    const certList = await screen.findByRole("list", { name: "Shared certificates in example.com move" });
    expect(within(certList).getByText("*.example.com")).toBeVisible();
    expect(within(certList).getByText("Renews through Hetzner · public DNS points at Hetzner")).toBeVisible();
    expect(within(certList).getByText("*.staging.example.com")).toBeVisible();
    expect(within(certList).getByText("Can't renew through Hetzner")).toBeVisible();
    expect(within(certList).getByText("+1 shared certificate in another project")).toBeVisible();
  });
});
