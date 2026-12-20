// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  Connection,
  DomainSchema,
  DomainServerSchema,
  IngressNeedKind,
  type IngressServerSchema,
  IngressState,
  ListIngressResponseSchema,
  TrafficPathSchema,
  TrafficProblem,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { anApp, ENV, places } from "../../test/apps";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const web1 = aServer({ id: "srv_1", name: "web-1", connection: Connection.CONNECTED });
const web2 = aServer({ id: "srv_2", name: "web-2", connection: Connection.UNREACHABLE });
const web3 = aServer({ id: "srv_3", name: "web-3", connection: Connection.CONNECTED });

type Row = MessageInitShape<typeof IngressServerSchema>;

function ingress(servers: Row[], summary = { serving: 1, total: 3, dnsProviders: ["cloudflare"] }) {
  return create(ListIngressResponseSchema, { servers, summary });
}

const rows: Row[] = [
  {
    serverId: "srv_1",
    name: "web-1",
    region: "fra",
    addresses: ["192.0.2.1"],
    state: IngressState.SERVING,
    servingCount: 2,
    share: 0.75,
    domains: [
      { domain: "shop.example.com", serving: true },
      { domain: "api.example.com", serving: true },
    ],
  },
  {
    serverId: "srv_2",
    name: "web-2",
    state: IngressState.NOT_SERVING,
    problem: TrafficProblem.OFFLINE,
    domains: [{ domain: "shop.example.com", problem: TrafficProblem.OFFLINE }],
    need: { kind: IngressNeedKind.BRING_BACK },
  },
  {
    serverId: "srv_3",
    name: "web-3",
    state: IngressState.LEAVING,
    stopsAt: timestampFromDate(new Date("2026-12-20T14:30:00Z")),
    share: 0.25,
    domains: [{ domain: "own.example.org", serving: true, leaving: true }],
    need: {
      kind: IngressNeedKind.COPY_RECORDS,
      domain: "own.example.org",
      records: ["own.example.org. 60 IN A 192.0.2.1"],
    },
  },
];

function renderIngress(
  fleet: ReturnType<typeof aServer>[],
  res: ReturnType<typeof ingress> | (() => ReturnType<typeof ingress>) = ingress(rows),
  extra: Api = {},
) {
  const watch = feed<WatchServersResponse>();
  watch.push(...fleet.map(changed), snapshotComplete);
  const listIngress = vi.fn(() => (typeof res === "function" ? res() : res));
  const rendered = renderAt("/domains/ingress", {
    ...extra,
    resources: places(),
    servers: { watchServers: watch.stream },
    services: { listServices: () => ({ services: [anApp("web", "nginx:1.27")] }) },
    domains: { listDomains: () => ({ domains: [] }), listIngress, listTrafficPaths: () => ({}), ...extra.domains },
  });
  return { ...rendered, listIngress, watch };
}

describe("the Ingress tab", () => {
  it("lists each server with its state, share, domains and need, under the summary", async () => {
    renderIngress([web1, web2, web3]);
    const list = await screen.findByRole("list", { name: "Ingress servers" });
    expect(screen.getByText("1 of 3 serving · DNS at Cloudflare")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /Ingress/ })).toHaveAttribute("aria-current", "page");
    const one = within(list).getByText("web-1").closest("li") as HTMLElement;
    expect(one).toHaveTextContent("Serving");
    expect(one).toHaveTextContent("75% of connections");
    await userEvent.click(within(one).getByRole("button", { name: "2 domains" }));
    expect(within(one).getByText("api.example.com")).toBeInTheDocument();
    const three = within(list).getByText("web-3").closest("li") as HTMLElement;
    expect(three).toHaveTextContent("Leaving");
    expect(three).toHaveTextContent(/Stops at/);
    expect(within(three).getByRole("button", { name: "Copy records" })).toBeInTheDocument();
  });

  it("says a server whose status is old can't be told, with its age", async () => {
    renderIngress(
      [web1, web3],
      ingress([
        {
          serverId: "srv_1",
          name: "web-1",
          state: IngressState.UNKNOWN,
          readAt: timestampFromDate(new Date("2026-12-20T11:58:00Z")),
          domains: [{ domain: "shop.example.com", serving: true }],
        },
      ]),
    );
    const row = (await screen.findByText("web-1")).closest("li") as HTMLElement;
    expect(row).toHaveTextContent("Can't tell");
    expect(row).toHaveTextContent(/As it said at .+, over 30 s ago/);
  });

  it("shows no need where the control plane gave none", async () => {
    renderIngress([web1, web2, web3], ingress([{ ...rows[1], need: undefined } as Row]));
    const row = (await screen.findByText("web-2")).closest("li") as HTMLElement;
    expect(row).toHaveTextContent("Not serving");
    expect(within(row).queryByRole("button")).toHaveAccessibleName("1 domain");
  });

  it("has no tabs with one server, and the tab leads back to Domains", async () => {
    const { listIngress, router } = renderIngress([web1]);
    await waitFor(() => expect(router.state.location.pathname).toBe("/domains"));
    expect(await screen.findByRole("heading", { name: "Domains" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /Ingress/ })).toBeNull();
    expect(listIngress).not.toHaveBeenCalled();
  });

  it("is a card per server on a phone", async () => {
    onPhone();
    renderIngress([web1, web2, web3]);
    const list = await screen.findByRole("list", { name: "Ingress servers" });
    expect(
      within(list)
        .getAllByRole("listitem")
        .filter((li) => li.classList.contains("ingress-row")),
    ).toHaveLength(3);
  });
  it("reads a server the watch says went down as down, and keeps the last read, said out of date", async () => {
    let fail = false;
    const { watch, listIngress } = renderIngress([web1, web3], () => {
      if (fail) throw new ConnectError("temporary outage", Code.Unavailable);
      return ingress([rows[0], rows[2]] as Row[]);
    });
    await screen.findByText("1 of 2 serving · DNS at Cloudflare");
    fail = true;
    watch.push(changed(aServer({ id: "srv_1", name: "web-1", connection: Connection.UNREACHABLE })));
    await screen.findByText("0 of 2 serving · DNS at Cloudflare");
    const row = screen.getByText("web-1").closest("li") as HTMLElement;
    expect(row).toHaveTextContent("Not serving");
    expect(row).toHaveTextContent("Down");
    await waitFor(() => expect(listIngress).toHaveBeenCalledTimes(2), { timeout: 2_000 });
    expect(
      await screen.findByText("Could not refresh fleet traffic. These states may be out of date."),
    ).toBeInTheDocument();
  });

  it("says a domain nobody has looked at yet isn't known, and doesn't count it as serving", async () => {
    renderIngress(
      [web1, web3],
      ingress([
        {
          serverId: "srv_1",
          name: "web-1",
          state: IngressState.UNKNOWN,
          domains: [{ domain: "shop.example.com", unchecked: true }],
        },
      ]),
    );
    await screen.findByText("0 of 1 serving · DNS at Cloudflare");
    const row = screen.getByText("web-1").closest("li") as HTMLElement;
    await userEvent.click(within(row).getByRole("button", { name: "1 domain" }));
    expect(within(row).getByText("Not looked at yet")).toBeInTheDocument();
  });

  it("counts the tab on Domains from the traffic paths, asking nothing of its own", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(...[web1, web2, web3].map(changed), snapshotComplete);
    const listIngress = vi.fn(() => ingress(rows));
    const domain = create(DomainSchema, {
      name: "shop.example.com",
      environmentId: ENV,
      url: "https://shop.example.com",
      fleet: true,
      routes: [{ id: "rte_shop", name: "shop", service: "web", port: 80 }],
      servers: [
        create(DomainServerSchema, { serverId: "srv_1", serverName: "web-1" }),
        create(DomainServerSchema, { serverId: "srv_2", serverName: "web-2" }),
      ],
    });
    const path = create(TrafficPathSchema, {
      domain: "shop.example.com",
      environmentId: ENV,
      ingress: [
        { serverId: "srv_1", serverName: "web-1", healthy: true, share: 1 },
        { serverId: "srv_2", serverName: "web-2" },
      ],
      awaiting: [{ serverId: "srv_3", serverName: "web-3" }],
    });
    renderAt("/domains", {
      resources: places(),
      servers: { watchServers: watch.stream },
      services: { listServices: () => ({ services: [anApp("web", "nginx:1.27")] }) },
      domains: {
        listDomains: () => ({ domains: [domain] }),
        listIngress,
        listTrafficPaths: () => ({ paths: [path] }),
        getTrafficPath: () => ({ path }),
      },
    });
    const tabs = await screen.findByRole("navigation", { name: "Sites and ingress" });
    await waitFor(() => expect(within(tabs).getByRole("link", { name: /Ingress/ })).toHaveTextContent("3"));
    expect(listIngress).not.toHaveBeenCalled();
  });
});
