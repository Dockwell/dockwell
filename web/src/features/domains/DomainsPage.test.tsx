// SPDX-License-Identifier: AGPL-3.0-only

import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  Capability,
  CapabilityState,
  CertificateProblem,
  CertificateState,
  ChangeState,
  Connection,
  DomainCheckState,
  IngressProblem,
  type ProposeChangeRequest,
  PublishedState,
  Role,
  RouteWay,
  StrangerOutcome,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { focusManager, onlineManager } from "@tanstack/react-query";
import { act, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { anApp, ENV, places, projectPlaces, SERVER } from "../../test/apps";
import { authState, mira } from "../../test/auth";
import { moved, watched, webPlanned } from "../../test/changes";
import { type Api, feed, onPhone, renderAt, untilAborted } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const hz1 = aServer({ id: SERVER, name: "hz-1", inventory: { addresses: ["49.12.33.7"] } });
const hz2 = aServer({ id: "srv_2", name: "hz-2", inventory: { addresses: ["49.12.33.8"] } });
const web = anApp("web", "nginx:1.5");
const api_ = anApp("api", "ghcr.io/acme/api:1.0", { ports: [{ hostPort: 8080, containerPort: 3000 }] });

const certificate = (state: CertificateState, message = "", days?: number) => ({
  state,
  message,
  ...(days === undefined ? {} : { expireTime: timestampFromDate(new Date(Date.now() + days * 86_400_000 - 60_000)) }),
});

interface DomainInit {
  name: string;
  service?: string;
  environment?: string;
  /** What its one server says of it, or leave out for a server that hasn't. */
  certificate?: ReturnType<typeof certificate> & { problem?: CertificateProblem };
  route?: object;
  routes?: object[];
  server?: object;
  servers?: object[];
}

/** A domain as ListDomains has it: one route to service, on hz-1. */
function aDomain({ name, service = "web", environment = ENV, ...init }: DomainInit) {
  const id = name.replaceAll(".", "-");
  return {
    name,
    environmentId: environment,
    url: `https://${name}`,
    routes: init.routes ?? [{ id: `rte_${id}`, name: id, service, port: 80, ...init.route }],
    servers: init.servers ?? [
      {
        serverId: SERVER,
        serverName: "hz-1",
        ...(init.certificate ? { status: { domain: name, certificate: init.certificate } } : {}),
        ...init.server,
      },
    ],
  };
}

function api(
  domains: ReturnType<typeof aDomain>[],
  {
    services = [web],
    servers = [hz1],
    more = {},
  }: { services?: (typeof web)[]; servers?: (typeof hz1)[]; more?: Api } = {},
): Api {
  const watch = feed<WatchServersResponse>();
  watch.push(...servers.map(changed), snapshotComplete);
  return {
    resources: places(),
    services: { listServices: () => ({ services }) },
    servers: { watchServers: watch.stream },
    domains: {
      listDomains: (req) => ({
        domains: req.environment ? domains.filter((d) => d.environmentId === req.environment) : domains,
      }),
    },
    ...more,
  };
}

const rowOf = (name: string | RegExp) => screen.findByRole("row", { name });

/** The names of the rows shown, in their order. */
const namesShown = () =>
  screen
    .getAllByRole("row")
    .slice(1)
    .map((row) => row.querySelector(".domains-at")?.textContent);

const longAgo = timestampFromDate(new Date(Date.now() - 3_600_000));

/** What the API says of what lives where, with when routes last changed, a page of them at a time. */
function withRoutes(...pages: { id: string; updateTime?: typeof longAgo }[][]): Api["resources"] {
  return {
    listResources: (req) => {
      if (req.kind !== "route") return places().listResources(req);
      const at = Number(req.pageToken || 0);
      return { resources: pages[at] ?? [], nextPageToken: at + 1 < pages.length ? String(at + 1) : "" };
    },
  } as Api["resources"];
}

const issued = certificate(CertificateState.ISSUED, "", 47);
const wwwNoRecord =
  "No DNS record answers for www.example.com, so the certificate can't come. Add an A record for it pointing at 203.0.113.7. Dockwell tries again by itself.";
const noRecord =
  "No DNS record answers for app.example.com, so the certificate can't come. Add an A record for it pointing at 49.12.33.7. Dockwell tries again by itself.";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  focusManager.setFocused(undefined);
  onlineManager.setOnline(true);
});

describe("the list of domains", () => {
  it("keeps the name its room at any width: DNS goes under the status where the list is narrow (#1206 audit, A1)", async () => {
    const narrow = vi
      .spyOn(HTMLElement.prototype, "getBoundingClientRect")
      .mockReturnValue({ width: 600, height: 400, top: 0, left: 0, right: 600, bottom: 400, x: 0, y: 0 } as DOMRect);
    try {
      renderAt("/domains", api([aDomain({ name: "shop.example.com", certificate: issued })]));
      const row = await rowOf(/shop\.example\.com/);
      const table = screen.getByRole("table", { name: "Domains" });
      await waitFor(() => expect(within(table).getByRole("columnheader", { name: "Status and DNS" })).toBeVisible());
      expect(within(table).queryByRole("columnheader", { name: "DNS" })).toBeNull();
      expect(within(table).getAllByRole("columnheader")[0]).toHaveClass("is-primary");
      // The name breaks after its dots, never a letter at a time.
      const name = row.querySelector(".domains-at");
      expect(name?.textContent).toBe("shop.example.com");
      expect(name?.querySelectorAll("wbr")).toHaveLength(2);
    } finally {
      narrow.mockRestore();
    }
  });

  it("says where each stands in the words an app's page has for it", async () => {
    const { container } = renderAt(
      "/domains",
      api([
        aDomain({ name: "a.example.com", certificate: issued }),
        aDomain({ name: "b.example.com", certificate: certificate(CertificateState.PENDING, "On its way.") }),
        aDomain({ name: "c.example.com", certificate: certificate(CertificateState.FAILED, noRecord) }),
        aDomain({ name: "d.example.com", certificate: certificate(CertificateState.NONE), route: { tls: "off" } }),
        aDomain({
          name: "e.example.com",
          certificate: certificate(CertificateState.NONE),
          route: { tls: "off", plainForAnyone: true },
        }),
        aDomain({
          name: "f.example.com",
          certificate: certificate(CertificateState.ISSUED, "Renewing it is failing."),
        }),
      ]),
    );
    expect(await rowOf(/a\.example\.com/)).toHaveTextContent("Valid for 47 days");
    expect(await rowOf(/b\.example\.com/)).toHaveTextContent("Issuing");
    expect(await rowOf(/c\.example\.com/)).toHaveTextContent("Failed");
    expect(await rowOf(/d\.example\.com/)).toHaveTextContent("HTTPS ends in front");
    expect(await rowOf(/e\.example\.com/)).toHaveTextContent("Plain HTTP");
    expect(await rowOf(/f\.example\.com/)).toHaveTextContent("Renewal failing");
    expect(container.querySelector(".page-lead")).toHaveTextContent("6 domains · 2 need a look");
    await expectAccessible(container);
  });

  it("never reads as serving what nothing has said, or what no server can say now", async () => {
    renderAt(
      "/domains",
      api([
        aDomain({ name: "nothing.example.com" }),
        aDomain({ name: "nowhere.example.com", servers: [] }),
        aDomain({ name: "gone.example.com", certificate: issued, server: { stale: true } }),
      ]),
    );
    for (const name of [/^nothing/, /^nowhere/, /^gone/]) {
      expect((await rowOf(name)).querySelector(".dw-tone-healthy")).toBeNull();
    }
    expect(await rowOf(/^nothing/)).toHaveTextContent("Issuing");
    expect(await rowOf(/^nowhere/)).toHaveTextContent("No server");
    const gone = await rowOf(/^gone/);
    expect(gone).toHaveTextContent("Server down");
    expect(within(gone).queryByRole("link", { name: "Open gone.example.com" })).toBeNull();
    // What it last said is said as that, with where to look.
    expect(gone).toHaveTextContent(/hz-1 is down, so this is what it last said.*Valid for 47 days/);
    expect(within(gone).getByRole("link", { name: "Check its page" })).toHaveAttribute("href", `/servers/${SERVER}`);
  });

  it("says at once that a server has gone quiet, as that started before this visit", async () => {
    const connected = aServer({ id: SERVER, name: "hz-1", connectTime: longAgo });
    const { container } = renderAt(
      "/domains",
      api([aDomain({ name: "quiet.example.com" })], {
        servers: [connected],
        more: { resources: withRoutes([{ id: "rte_quiet-example-com", updateTime: longAgo }]) },
      }),
    );
    await waitFor(async () => expect(await rowOf(/quiet/)).toHaveTextContent("No report"));
    expect(await rowOf(/quiet/)).toHaveTextContent("hz-1 hasn't reported yet.");
    expect(within(await rowOf(/quiet/)).queryByText("Issuing")).toBeNull();
    expect(container.querySelector(".page-lead")).toHaveTextContent("1 domain · 1 needs a look");
  });

  it("gives a server its minute from when it connected, or the route last changed", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const justNow = timestampFromDate(new Date());
    const cases = [
      { connectTime: justNow, updateTime: longAgo },
      { connectTime: longAgo, updateTime: justNow },
    ];
    for (const { connectTime, updateTime } of cases) {
      const { unmount } = renderAt(
        "/domains",
        api([aDomain({ name: "quiet.example.com" })], {
          servers: [aServer({ id: SERVER, name: "hz-1", connectTime })],
          more: { resources: withRoutes([{ id: "rte_quiet-example-com", updateTime }]) },
        }),
      );
      await screen.findByRole("row", { name: /quiet/ });
      await vi.advanceTimersByTimeAsync(1_000);
      expect(await rowOf(/quiet/)).toHaveTextContent("Issuing");
      unmount();
    }
  });

  it("finds when a route changed however many there are, a page at a time", async () => {
    const connected = aServer({ id: SERVER, name: "hz-1", connectTime: longAgo });
    renderAt(
      "/domains",
      api([aDomain({ name: "quiet.example.com" })], {
        servers: [connected],
        more: {
          resources: withRoutes(
            [{ id: "rte_other", updateTime: longAgo }],
            [{ id: "rte_quiet-example-com", updateTime: longAgo }],
          ),
        },
      }),
    );
    await waitFor(async () => expect(await rowOf(/quiet/)).toHaveTextContent("No report"));
  });

  it("says a server has gone quiet on a domain, once it has been a while", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt("/domains", api([aDomain({ name: "quiet.example.com" })]));
    expect(await rowOf(/quiet/)).toHaveTextContent("Issuing");
    await vi.advanceTimersByTimeAsync(61_000);
    expect(await rowOf(/quiet/)).toHaveTextContent("No report");
    expect(await rowOf(/quiet/)).toHaveTextContent("hz-1 hasn't reported yet.");
  });

  it("marks what a domain reaches by its route, while the apps are still loading or can't be read", async () => {
    renderAt(
      "/domains",
      api(
        [
          aDomain({ name: "app.example.com", certificate: issued }),
          aDomain({ name: "port.example.com", service: "", certificate: issued, route: { hostPort: 9000, port: 0 } }),
        ],
        { more: { services: { listServices: () => new Promise(() => {}) } } },
      ),
    );
    const app = await rowOf(/^app\.example\.com/);
    expect(app.querySelector(".domains-reaches-mark")).toHaveClass("is-app");
    const port = await rowOf(/^port\.example\.com/);
    expect(port.querySelector(".domains-reaches-mark")).toHaveClass("is-server");
  });

  it("leads each row to its app, in its environment, as a name means something only in one", async () => {
    const user = userEvent.setup();
    const staging = anApp(
      "web",
      "nginx:1.5",
      {},
      { id: "svc_web_staging", resource: { kind: "service", scope: "env_staging", name: "web" } },
    );
    const { router } = renderAt(
      "/domains",
      api(
        [
          aDomain({ name: "prod.example.com", certificate: issued }),
          aDomain({ name: "staging.example.com", certificate: issued, environment: "env_staging" }),
          aDomain({ name: "port.example.com", service: "", certificate: issued, route: { hostPort: 9000, port: 0 } }),
          aDomain({ name: "old.example.com", service: "deleted", certificate: issued }),
        ],
        { services: [web, staging] },
      ),
    );
    const prod = await rowOf(/prod\.example\.com/);
    expect(within(prod).getByRole("link", { name: "web" })).toHaveAttribute("href", "/apps/svc_web");
    const other = await rowOf(/staging\.example\.com/);
    expect(within(other).getByRole("link", { name: "web" })).toHaveAttribute("href", "/apps/svc_web_staging");
    // A port on the server is no app's, and what's gone has nowhere to lead.
    const port = await rowOf(/port\.example\.com/);
    expect(port).toHaveTextContent("port 9000 on the server");
    expect(within(port).queryByRole("link", { name: /port 9000/ })).toBeNull();
    await user.click(port);
    const old = await rowOf(/old\.example\.com/);
    expect(old).toHaveTextContent("deleted");
    expect(within(old).queryByRole("link", { name: "deleted" })).toBeNull();
    await user.click(old);
    expect(router.state.location.pathname).toBe("/domains");

    await user.click(other);
    await waitFor(() => expect(router.state.location.pathname).toBe("/apps/svc_web_staging"));
  });

  it("opens the app from the row, and leaves a link in the row to do its own job", async () => {
    const user = userEvent.setup();
    const { router } = renderAt(
      "/domains",
      api([aDomain({ name: "gone.example.com", certificate: issued, server: { stale: true } })]),
    );
    const row = await rowOf(/gone/);
    await user.click(within(row).getByRole("link", { name: "Check its page" }));
    await waitFor(() => expect(router.state.location.pathname).toBe(`/servers/${SERVER}`));
  });

  it("makes rows keyboard reachable when they offer actions", async () => {
    const user = userEvent.setup();
    renderAt(
      "/domains",
      api([
        aDomain({ name: "app.example.com", certificate: issued }),
        aDomain({ name: "port.example.com", service: "", certificate: issued, route: { hostPort: 9000, port: 0 } }),
        aDomain({ name: "old.example.com", service: "deleted", certificate: issued }),
      ]),
    );
    const app = await rowOf(/^app\.example\.com/);
    const port = await rowOf(/^port\.example\.com/);
    const old = await rowOf(/^old\.example\.com/);
    expect(app).toHaveAttribute("tabindex", "0");
    expect(port).toHaveAttribute("tabindex", "0");
    expect(old).toHaveAttribute("tabindex", "0");
    expect(port).not.toHaveClass("is-clickable");

    // Tabbing goes past each, to what's in it that does something: its link, who gets in, its DNS, and its menu.
    within(app).getByRole("link", { name: "Open app.example.com" }).focus();
    await user.tab();
    expect(within(app).getByRole("button", { name: "Make app.example.com private" })).toHaveFocus();
    await user.tab();
    expect(within(app).getByRole("button", { name: "Check DNS for app.example.com now" })).toHaveFocus();
    await user.tab();
    expect(within(app).getByRole("button", { name: "Actions for app.example.com" })).toHaveFocus();
    await user.tab();
    expect(port).toHaveFocus();
    await user.keyboard("{Shift>}{F10}{/Shift}");
    expect(screen.getByRole("menuitem", { name: "Open port.example.com" })).toHaveFocus();
  });

  it("reads a certificate past its end as expired, in red, with what to do", async () => {
    const expired = certificate(CertificateState.ISSUED, "", -2);
    const { container } = renderAt("/domains", api([aDomain({ name: "old.example.com", certificate: expired })]));
    const row = await rowOf(/old\.example\.com/);
    expect(row).toHaveTextContent("Expired");
    expect(row).not.toHaveTextContent("Valid");
    expect(row.querySelector(".dw-tone-healthy")).toBeNull();
    expect(row.querySelector(".dw-tone-critical")).not.toBeNull();
    expect(row.querySelector(".domains-note")).toHaveClass("is-failed");
    expect(row).toHaveTextContent(/The certificate on hz-1 ran out .+, so browsers refuse it\./);
    expect(within(row).getByRole("link", { name: "Check its page" })).toHaveAttribute("href", `/servers/${SERVER}`);
    expect(within(row).queryByRole("link", { name: /^Open / })).toBeNull();
    expect(container.querySelector(".page-lead")).toHaveTextContent("1 domain · 1 needs a look");
  });

  it("says why renewing failed, with a certificate that has run out", async () => {
    const said = "Renewing it failed: the certificate authority's rate limit was hit.";
    renderAt(
      "/domains",
      api([aDomain({ name: "old.example.com", certificate: certificate(CertificateState.ISSUED, said, -2) })]),
    );
    const row = await rowOf(/old\.example\.com/);
    expect(row).toHaveTextContent("Expired");
    expect(row).toHaveTextContent(said);
  });

  it("opens the same app's domain form when a free test address is rate limited", async () => {
    const name = "web.203-0-113-10.sslip.io";
    const user = userEvent.setup();
    renderAt(
      "/domains",
      api([
        aDomain({
          name,
          certificate: {
            ...certificate(CertificateState.FAILED, "The certificate authority's rate limit was hit."),
            problem: CertificateProblem.RATE_LIMITED,
          },
        }),
      ]),
    );
    const row = await rowOf(new RegExp(name.replaceAll(".", "\\.")));
    await user.click(within(row).getByRole("button", { name: "Add your own domain" }));
    expect(await screen.findByRole("dialog", { name: "Add a domain to web" })).toBeVisible();
  });

  it("measures again whether the line holds the note when the row draws again, not only when its width changes", async () => {
    const user = userEvent.setup();
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        disconnect() {}
      },
    );
    let height = 0;
    const tall = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockImplementation(() => height);
    try {
      renderAt(
        "/domains",
        api([aDomain({ name: "app.example.com", certificate: certificate(CertificateState.FAILED, noRecord) })]),
      );
      const row = await rowOf(/app\.example\.com/);
      expect(within(row).queryByRole("button", { name: /^More about/ })).toBeNull();
      // The words outgrow the line with the width unchanged, as when the list's next read
      // says more: the next time the row draws, More is there.
      height = 40;
      await user.type(screen.getByRole("searchbox", { name: /Filter/ }), "app");
      expect(
        await within(await rowOf(/app\.example\.com/)).findByRole("button", { name: "More about app.example.com" }),
      ).toBeVisible();
    } finally {
      tall.mockRestore();
      vi.unstubAllGlobals();
    }
  });

  it("doesn't cut short a note that ends in its own way to put it right", async () => {
    // However long the line, a note with a link in it is never one line with More, as
    // the link would be out of sight and still in the tab order.
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        disconnect() {}
      },
    );
    const tall = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(40);
    try {
      renderAt("/domains", api([aDomain({ name: "old.example.com", certificate: issued, server: { stale: true } })]));
      const row = await rowOf(/old\.example\.com/);
      await waitFor(() => expect(row.querySelector(".domains-note-text")).not.toHaveClass("is-one-line"));
      expect(within(row).getByRole("link", { name: "Check its page" })).toBeVisible();
      expect(within(row).queryByRole("button", { name: /^More about/ })).toBeNull();
    } finally {
      tall.mockRestore();
      vi.unstubAllGlobals();
    }
  });

  it("says a server that isn't connected last said a certificate had run out, not that it's valid", async () => {
    const expired = certificate(CertificateState.ISSUED, "", -2);
    renderAt("/domains", api([aDomain({ name: "old.example.com", certificate: expired, server: { stale: true } })]));
    const row = await rowOf(/old\.example\.com/);
    expect(row).toHaveTextContent("Server down");
    expect(row).toHaveTextContent(/what it last said.*Expired/);
    expect(row).not.toHaveTextContent("Valid");
  });

  it("goes by the control plane's clock, so a browser days ahead doesn't call a good certificate expired", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const domains = [aDomain({ name: "good.example.com", certificate: issued })];
    // What the control plane stamps a server with says how far out this browser is.
    const stamped = timestampFromDate(new Date());
    const watch = feed<WatchServersResponse>();
    watch.push(changed(hz1), snapshotComplete, changed(aServer({ id: SERVER, name: "hz-1", lastSeenTime: stamped })));
    vi.setSystemTime(Date.now() + 60 * 86_400_000);
    renderAt("/domains", api(domains, { more: { servers: { watchServers: watch.stream } } }));
    await waitFor(async () => expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days"));
  });

  it("separates where a domain is, once it says both its servers and its environment", async () => {
    renderAt(
      "/domains",
      api([aDomain({ name: "app.example.com", certificate: issued })], {
        servers: [hz1, hz2],
        more: { resources: places("staging") },
      }),
    );
    await waitFor(async () => expect(await rowOf(/app\.example\.com/)).toHaveTextContent("hz-1 · production"));
  });

  it("says a domain served from every server in words, where a server's name reads as a name", async () => {
    const everywhere = {
      ...aDomain({
        name: "app.example.com",
        certificate: issued,
        servers: [
          { serverId: SERVER, serverName: "hz-1", status: { domain: "app.example.com", certificate: issued } },
          { serverId: "srv_2", serverName: "hz-2", status: { domain: "app.example.com", certificate: issued } },
        ],
      }),
      fleet: true,
    };
    const { unmount } = renderAt(
      "/domains",
      api([everywhere], {
        servers: [hz1, hz2],
        more: { resources: places("staging") },
      }),
    );
    await waitFor(async () => expect(await rowOf(/app\.example\.com/)).toHaveTextContent("Every server · production"));
    const row = await rowOf(/app\.example\.com/);
    expect(
      within(row)
        .getByText(/Every server/)
        .closest("code"),
    ).toBeNull();
    unmount();

    // N2: when a fleet domain is not yet placed on every fleet server, name the servers it actually serves from.
    const partial = { ...aDomain({ name: "app.example.com", certificate: issued }), fleet: true };
    renderAt(
      "/domains",
      api([partial], {
        servers: [hz1, hz2],
        more: { resources: places("staging") },
      }),
    );
    await waitFor(async () => expect(await rowOf(/app\.example\.com/)).toHaveTextContent("hz-1 · production"));
    expect(within(await rowOf(/app\.example\.com/)).queryByText(/Every server/)).toBeNull();
  });

  it("gives each path of a domain its own row, and says what's wrong with the domain once", async () => {
    renderAt(
      "/domains",
      api(
        [
          aDomain({
            name: "app.example.com",
            certificate: certificate(CertificateState.FAILED, noRecord),
            routes: [
              { id: "rte_1", name: "root", service: "web", port: 80 },
              { id: "rte_2", name: "api", service: "api", path: "/api", port: 3000 },
            ],
          }),
        ],
        { services: [web, api_] },
      ),
    );
    const root = await screen.findByRole("row", { name: /^app\.example\.com(?!\/api)/ });
    const path = await rowOf(/app\.example\.com\/api/);
    expect(within(root).getByRole("link", { name: "web" })).toHaveAttribute("href", "/apps/svc_web");
    expect(within(path).getByRole("link", { name: "api" })).toHaveAttribute("href", "/apps/svc_api");
    expect(root).toHaveTextContent("No DNS record answers");
    expect(path).not.toHaveTextContent("No DNS record answers");
    expect(path).toHaveTextContent("Failed");
    // One domain, however many paths.
    expect(document.querySelector(".page-lead")).toHaveTextContent("1 domain · 1 needs a look");
  });

  it("says what's wrong with a failing domain, with the fix", async () => {
    renderAt(
      "/domains",
      api([aDomain({ name: "app.example.com", certificate: certificate(CertificateState.FAILED, noRecord) })]),
    );
    const row = await rowOf(/app\.example\.com/);
    expect(row).toHaveTextContent(noRecord);
    expect(within(row).queryByRole("link", { name: "Open app.example.com" })).toBeNull();
  });

  it("keeps what's wrong to a line, with More for the rest and the fix beside it", async () => {
    const user = userEvent.setup();
    // jsdom lays nothing out, so the line is said to hold more than it shows.
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        disconnect() {}
      },
    );
    const tall = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(40);
    try {
      renderAt(
        "/domains",
        api([aDomain({ name: "app.example.com", certificate: certificate(CertificateState.FAILED, noRecord) })]),
      );
      const row = await rowOf(/app\.example\.com/);
      const text = row.querySelector(".domains-note-text");
      expect(text).toHaveClass("is-one-line");
      // Each row's toggle is named for its domain, so a list of buttons tells them apart.
      const more = await within(row).findByRole("button", { name: "More about app.example.com" });
      expect(more).toHaveTextContent("More");
      expect(more).toHaveAttribute("aria-controls", text?.id ?? "");
      await user.click(more);
      expect(text).not.toHaveClass("is-one-line");
      expect(within(row).getByRole("button", { name: "Less about app.example.com" })).toHaveAttribute(
        "aria-expanded",
        "true",
      );
    } finally {
      tall.mockRestore();
      vi.unstubAllGlobals();
    }
  });

  it("says where a domain that redirects sends, in place of an app", async () => {
    renderAt(
      "/domains",
      api([
        aDomain({
          name: "www.example.com",
          certificate: issued,
          route: {
            service: "",
            port: 0,
            redirect: { to: "https://example.com/blog", temporary: false, dropPath: false },
          },
        }),
      ]),
    );
    const row = await rowOf(/www\.example\.com/);
    expect(row).toHaveTextContent("Redirects to example.com/blog");
    expect(row.querySelector(".domains-reaches-mark")).toHaveClass("is-redirect");
    expect(within(row).queryByRole("link", { name: /^web/ })).toBeNull();
    // A redirect has nothing behind it to protect, so it's never made private.
    expect(within(row).queryByRole("button", { name: /private|Who gets in/ })).toBeNull();
  });

  it("folds www that only redirects to its bare domain into that domain's row", async () => {
    const www = aDomain({
      name: "www.example.com",
      certificate: issued,
      route: { service: "", port: 0, redirect: { to: "https://example.com", temporary: false, dropPath: false } },
    });
    renderAt("/domains", api([aDomain({ name: "example.com", certificate: issued }), www]));
    // On the list, in its Redirects column (#820).
    expect(await screen.findByRole("columnheader", { name: "Redirects" })).toBeVisible();
    expect(await rowOf(/^example\.com/)).toHaveTextContent("from www");
    expect(screen.queryByRole("row", { name: /^www\.example\.com/ })).toBeNull();
  });

  it("never folds www that needs a look: its own row says why, with what to do", async () => {
    const www = aDomain({
      name: "www.example.com",
      certificate: certificate(CertificateState.FAILED, wwwNoRecord),
      route: { service: "", port: 0, redirect: { to: "https://example.com", temporary: false, dropPath: false } },
    });
    const { container } = renderAt("/domains", api([aDomain({ name: "example.com", certificate: issued }), www]));
    expect(await rowOf(/^example\.com/)).not.toHaveTextContent("Redirects: www → example.com");
    expect(container.querySelector(".page-lead")).toHaveTextContent("2 domains · 1 needs a look");
    const own = await rowOf(/^www\.example\.com/);
    // The certificate's own words, with the record to add.
    expect(own).toHaveTextContent("Add an A record for it pointing at 203.0.113.7.");
  });

  it("says where a redirect isn't served, as its server's agent is too old, with the way to update it", async () => {
    renderAt(
      "/domains",
      api([
        aDomain({
          name: "www.example.com",
          certificate: issued,
          route: { service: "", port: 0, redirect: { to: "https://example.org", temporary: false, dropPath: false } },
          server: { redirectUnserved: true },
        }),
      ]),
    );
    const row = await rowOf(/^www\.example\.com/);
    expect(row).toHaveTextContent("Not served on hz-1");
    expect(within(row).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      `/fleet-actions?servers=${SERVER}&action=upgrade`,
    );
  });

  it("never folds www that isn't served somewhere: its row says where, with the fix", async () => {
    const www = aDomain({
      name: "www.example.com",
      certificate: issued,
      route: { service: "", port: 0, redirect: { to: "https://example.com", temporary: false, dropPath: false } },
      server: { redirectUnserved: true },
    });
    const { container } = renderAt("/domains", api([aDomain({ name: "example.com", certificate: issued }), www]));
    expect(await rowOf(/^example\.com/)).not.toHaveTextContent("Redirects: www → example.com");
    expect(container.querySelector(".page-lead")).toHaveTextContent("2 domains · 1 needs a look");
    const own = await rowOf(/^www\.example\.com/);
    expect(own).toHaveTextContent("Not served on hz-1");
    expect(within(own).getByRole("link", { name: "Upgrade agent" })).toBeVisible();
  });

  it("keeps www's own row where its bare domain is in another environment", async () => {
    const www = aDomain({
      name: "www.example.com",
      environment: "env_other",
      certificate: issued,
      route: { service: "", port: 0, redirect: { to: "https://example.com", temporary: false, dropPath: false } },
    });
    renderAt("/domains", api([aDomain({ name: "example.com", certificate: issued }), www]));
    expect(await rowOf(/^example\.com/)).not.toHaveTextContent("Redirects: www → example.com");
    expect(await rowOf(/^www\.example\.com/)).toBeVisible();
  });

  it("keeps www's own row where its bare domain isn't listed", async () => {
    renderAt(
      "/domains",
      api([
        aDomain({
          name: "www.example.com",
          certificate: issued,
          route: { service: "", port: 0, redirect: { to: "https://example.com", temporary: false, dropPath: false } },
        }),
      ]),
    );
    expect(await rowOf(/^www\.example\.com/)).toHaveTextContent("Redirects to example.com");
  });

  it("says what an ingress that's down does to a domain with a good certificate", async () => {
    const held = "1Panel-openresty holds port 80, so Caddy can't start. Stop it, or move it to another port.";
    renderAt(
      "/domains",
      api([aDomain({ name: "app.example.com", certificate: issued, server: { ingress: { message: held } } })]),
    );
    const row = await rowOf(/app\.example\.com/);
    expect(row).toHaveTextContent("Failed");
    expect(row).toHaveTextContent(held);
  });

  it("opens the log on the domain's server when Caddy stops", async () => {
    const user = userEvent.setup();
    const readLogs = vi.fn(() => ({ chunks: [{ lines: [{ text: "Caddy shut down" }] }] }));
    renderAt(
      "/domains",
      api(
        [
          aDomain({
            name: "app.example.com",
            certificate: issued,
            server: { ingress: { problem: IngressProblem.NOT_RUNNING } },
          }),
        ],
        { more: { logs: { readLogs } } },
      ),
    );
    const row = await rowOf(/app\.example\.com/);
    expect(row).toHaveTextContent("Caddy isn't running on hz-1, so its routes don't answer.");
    await user.click(within(row).getByRole("button", { name: "Show Caddy's log" }));
    const log = await screen.findByRole("dialog", { name: "Caddy's log" });
    expect(await within(log).findByText("Caddy shut down")).toBeVisible();
    expect(readLogs).toHaveBeenCalledWith(
      expect.objectContaining({ server: SERVER, id: "dockwell-ingress" }),
      expect.anything(),
    );
  });

  it("offers the form's switch where the server's words name it", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const refused =
      "A certificate authority can't reach app.example.com. If a tunnel or a proxy ends TLS in front of this server, set tls to off on its routes.";
    renderAt(
      "/domains",
      api([aDomain({ name: "app.example.com", certificate: certificate(CertificateState.FAILED, refused) })], {
        more: {
          changes: {
            watchChange: feed<WatchChangeResponse>().stream,
            discardChange: () => ({}),
            proposeChange: (req) => {
              edits.push(...req.edits);
              return { change: webPlanned() };
            },
          },
        },
      }),
    );
    const row = await rowOf(/app\.example\.com/);
    expect(row).toHaveTextContent(`turn on "A tunnel or a proxy in front handles HTTPS" for this domain`);
    expect(row).not.toHaveTextContent("set tls to off");
    await user.click(within(row).getByRole("button", { name: "It's behind a tunnel or a proxy" }));
    const sheet = await screen.findByRole("dialog", { name: "Move app.example.com behind what's in front" });
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.resource).toMatchObject({ kind: "route", scope: ENV, name: "app-example-com" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({ domain: "app.example.com", service: "web", tls: "off" });
  });

  describe("a website's domain, with www in its list", () => {
    const refused =
      "A certificate authority can't reach example.com. If a tunnel or a proxy ends TLS in front of this server, set tls to off on its routes.";
    const site = () => ({
      id: "prj_site",
      name: "example-com",
      domain: "example.com",
      environmentId: ENV,
      spec: {
        serves: { case: "proxy" as const, value: { url: "https://backend.example.com" } },
        redirectFrom: ["www.example.com"],
      },
    });
    const domains = (route: object, wwwTo: string) => [
      aDomain({ name: "example.com", certificate: certificate(CertificateState.FAILED, refused), route }),
      aDomain({
        name: "www.example.com",
        route: {
          name: "www-example-com",
          service: "",
          port: 0,
          redirect: { to: wwwTo, temporary: false, dropPath: false },
          ...route,
        },
      }),
      aDomain({
        name: "promo.example.com",
        route: {
          name: "promo",
          service: "",
          port: 0,
          redirect: { to: "https://example.com", temporary: false, dropPath: false },
        },
      }),
    ];
    const move = async (route: object, out: boolean, wwwTo = "https://example.com") => {
      const user = userEvent.setup();
      const edits: ProposeChangeRequest["edits"] = [];
      renderAt(
        "/domains",
        api(domains(route, wwwTo), {
          more: {
            websites: { listWebsites: () => ({ websites: [site()] }) },
            changes: {
              watchChange: feed<WatchChangeResponse>().stream,
              discardChange: () => ({}),
              proposeChange: (req) => {
                edits.push(...req.edits);
                return { change: webPlanned() };
              },
            },
          },
        }),
      );
      const row = await rowOf(/^example\.com/);
      await user.click(within(row).getByRole("button", { name: "It's behind a tunnel or a proxy" }));
      const sheet = await screen.findByRole("dialog", { name: "Move example.com behind what's in front" });
      if (out) await user.click(within(sheet).getByRole("switch", { name: /tunnel/i }));
      await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
      await screen.findByRole("dialog", { name: "Review plan" });
      return edits;
    };

    it("leaves a listed domain a person pointed elsewhere as it is", async () => {
      const edits = await move({}, false, "https://example.org");
      expect(edits.map((e) => e.resource?.name)).toEqual(["example-com"]);
    });

    it("moves www behind the tunnel with it, and not a redirect a person made", async () => {
      const edits = await move({}, false);
      expect(edits.map((e) => e.resource?.name)).toEqual(["example-com", "www-example-com"]);
      expect(edits[1]?.spec?.kind.value).toMatchObject({
        domain: "www.example.com",
        redirect: { to: "https://example.com" },
        tls: "off",
        trustedProxies: ["127.0.0.1"],
      });
    });

    it("moves www out from behind the tunnel with it", async () => {
      const edits = await move({ tls: "off", trustedProxies: ["127.0.0.1"] }, true);
      expect(edits.map((e) => e.resource?.name)).toEqual(["example-com", "www-example-com"]);
      expect(edits[1]?.spec?.kind.value).toMatchObject({
        domain: "www.example.com",
        tls: "",
        trustedProxies: [],
        plainForAnyone: false,
      });
    });

    it("names the website rather than its internal web service, and moves or blocks a website domain cleanly (E2, L1, H1)", async () => {
      const user = userEvent.setup();
      const siteDomain = aDomain({
        name: "blog.example.com",
        environment: "env_site",
        route: { name: "blog", service: "web", port: 8080 },
      });
      const aliasDomain = aDomain({
        name: "alias.example.com",
        environment: "env_site",
        route: { name: "alias", service: "web", port: 8080 },
      });
      const blogSite = {
        ...site(),
        id: "prj_blog",
        name: "blog-example-com",
        domain: "blog.example.com",
        environmentId: "env_site",
      };
      const otherApp = anApp("storefront", "nginx:1.27", {}, { id: "svc_store" });
      const edits: ProposeChangeRequest["edits"] = [];
      const first = renderAt(
        "/domains",
        api([siteDomain, aliasDomain], {
          services: [otherApp],
          more: {
            websites: { listWebsites: () => ({ websites: [blogSite] }) },
            changes: {
              watchChange: feed<WatchChangeResponse>().stream,
              discardChange: () => ({}),
              proposeChange: (req) => {
                edits.push(...req.edits);
                return { change: webPlanned() };
              },
            },
          },
        }),
      );
      // L1: primary domain row shows "Website" without repeating the domain name; secondary domain shows primary domain as subline.
      const row = await rowOf(/^blog\.example\.com/);
      const link = within(row).getByRole("link", { name: "Website" });
      expect(link).toHaveAttribute("href", "/websites/prj_blog");
      expect(within(row).getAllByText("blog.example.com")).toHaveLength(1);
      expect(within(row).queryByText(/^web$/)).toBeNull();

      const aliasRow = await rowOf(/^alias\.example\.com/);
      expect(within(aliasRow).getByRole("link", { name: "Website" })).toHaveAttribute("href", "/websites/prj_blog");
      expect(within(aliasRow).getByText("blog.example.com")).toBeVisible();

      // H1 (permitted): Add a domain sees the domain across environments and deletes the website's route in the same proposal.
      const add = await screen.findByRole("button", { name: "Add a domain" });
      await waitFor(() => expect(add).not.toHaveAttribute("aria-disabled", "true"));
      await user.click(add);
      const sheet = await screen.findByRole("dialog", { name: /^Add a domain/ });
      await user.type(within(sheet).getByLabelText("Domain"), "blog.example.com");
      expect(
        await within(sheet).findByText("blog.example.com is the website's address now. Going on moves it to this app."),
      ).toBeVisible();
      expect(sheet).not.toHaveTextContent(/goes to web now/);
      await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
      await screen.findByRole("dialog", { name: "Review plan" });
      expect(edits).toEqual([
        expect.objectContaining({
          delete: true,
          resource: expect.objectContaining({ kind: "route", scope: "env_site", name: "blog" }),
        }),
        expect.objectContaining({
          resource: expect.objectContaining({ kind: "route", scope: ENV }),
          spec: expect.objectContaining({
            kind: expect.objectContaining({
              case: "route",
              value: expect.objectContaining({ domain: "blog.example.com", service: "storefront" }),
            }),
          }),
        }),
      ]);
      first.unmount();

      // H1 (blocked): a developer without permission on the website's environment is stopped in place with a link to the website.
      const blockedEdits: ProposeChangeRequest["edits"] = [];
      renderAt(
        "/domains",
        api([siteDomain], {
          services: [otherApp],
          more: {
            auth: {
              getAuthState: () =>
                authState({
                  user: { ...mira, role: Role.UNSPECIFIED },
                  grants: [
                    { projectId: "prj_1", role: Role.DEVELOPER },
                    { projectId: "prj_blog", role: Role.VIEWER },
                  ],
                }),
            },
            resources: {
              listResources: (req) => {
                const base = places().listResources(req);
                if (req.kind === "environment") {
                  return {
                    resources: [
                      ...base.resources,
                      { id: "env_site", resource: { kind: "environment", scope: "prj_blog", name: "production" } },
                    ],
                  };
                }
                if (req.kind === "project") {
                  return {
                    resources: [
                      ...base.resources,
                      { id: "prj_blog", resource: { kind: "project", scope: "org_1", name: "blog-example-com" } },
                    ],
                  };
                }
                return base;
              },
            },
            websites: { listWebsites: () => ({ websites: [blogSite] }) },
            changes: {
              watchChange: feed<WatchChangeResponse>().stream,
              discardChange: () => ({}),
              proposeChange: (req) => {
                blockedEdits.push(...req.edits);
                return { change: webPlanned() };
              },
            },
          },
        }),
      );
      const addBlocked = await screen.findByRole("button", { name: "Add a domain" });
      await waitFor(() => expect(addBlocked).not.toHaveAttribute("aria-disabled", "true"));
      await user.click(addBlocked);
      const blockedSheet = await screen.findByRole("dialog", { name: /^Add a domain/ });
      await user.type(within(blockedSheet).getByLabelText("Domain"), "blog.example.com");
      expect(
        await within(blockedSheet).findByText(
          "blog.example.com is the website's address, so moving it changes the website too. Only a developer or more can do this. Ask an admin to change your role.",
        ),
      ).toBeVisible();
      expect(within(blockedSheet).getByRole("link", { name: "Open the website" })).toHaveAttribute(
        "href",
        "/websites/prj_blog/configuration",
      );
      expect(within(blockedSheet).getByRole("button", { name: /Review plan/ })).toBeDisabled();
      expect(blockedEdits).toHaveLength(0);
    });
  });

  it("moves a private route behind what's in front with who gets in, and held, as they are", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const signIn = { provider: "ours", emails: ["mira@example.com"], sessionHours: 12, generation: 2n };
    renderAt(
      "/domains",
      api(
        [
          aDomain({
            name: "app.example.com",
            certificate: certificate(
              CertificateState.FAILED,
              "A certificate authority can't reach app.example.com. If a tunnel or a proxy ends TLS in front of this server, set tls to off on its routes.",
            ),
            route: {
              held: true,
              allow: ["203.0.113.0/24"],
              users: ["mira"],
              signIn,
              trustedProxies: ["10.0.0.0/8"],
              publish: { way: RouteWay.PROXY, provider: "cloudflare" },
            },
          }),
        ],
        {
          more: {
            changes: {
              watchChange: feed<WatchChangeResponse>().stream,
              discardChange: () => ({}),
              proposeChange: (req) => {
                edits.push(...req.edits);
                return { change: webPlanned() };
              },
            },
          },
        },
      ),
    );
    const row = await rowOf(/app\.example\.com/);
    await user.click(within(row).getByRole("button", { name: "It's behind a tunnel or a proxy" }));
    const sheet = await screen.findByRole("dialog", { name: "Move app.example.com behind what's in front" });
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({
      domain: "app.example.com",
      held: true,
      tls: "off",
      trustedProxies: ["127.0.0.1"],
      access: { allow: ["203.0.113.0/24"], users: [{ name: "mira" }], signIn },
      // How it's published at Cloudflare stays, or the plan would take its records away.
      publish: { way: RouteWay.PROXY, provider: "cloudflare" },
    });
  });

  it("visits a domain over HTTPS behind a tunnel, as a visitor does, and only once it serves", async () => {
    renderAt(
      "/domains",
      api([
        aDomain({ name: "t.example.com", certificate: certificate(CertificateState.NONE), route: { tls: "off" } }),
        aDomain({ name: "p.example.com", certificate: certificate(CertificateState.PENDING) }),
      ]),
    );
    const row = await rowOf(/t\.example\.com/);
    expect(within(row).getByRole("link", { name: "Open t.example.com" })).toHaveAttribute(
      "href",
      "https://t.example.com",
    );
    expect(within(await rowOf(/p\.example\.com/)).queryByRole("link", { name: /^Open / })).toBeNull();
  });

  it("names the servers a domain is on once there's a choice of them, and not before", async () => {
    const { unmount } = renderAt("/domains", api([aDomain({ name: "app.example.com", certificate: issued })]));
    expect(await rowOf(/app\.example\.com/)).not.toHaveTextContent("hz-1");
    unmount();
    renderAt("/domains", api([aDomain({ name: "app.example.com", certificate: issued })], { servers: [hz1, hz2] }));
    await waitFor(async () => expect(await rowOf(/app\.example\.com/)).toHaveTextContent("hz-1"));
  });

  it("says where an app is when environments show", async () => {
    renderAt(
      "/domains",
      api([aDomain({ name: "app.example.com", certificate: issued })], {
        more: { resources: places("staging") },
      }),
    );
    await waitFor(async () => expect(await rowOf(/app\.example\.com/)).toHaveTextContent("production"));
  });
});

describe("DNS and certificates, as Domains-List has them", () => {
  /** A domain whose one server says what its certificate and DNS are. */
  const said = (name: string, cert: ReturnType<typeof certificate>, dns?: object) =>
    aDomain({ name, server: { status: { domain: name, certificate: cert, ...(dns ? { dns } : {}) } } });

  it("says where each name's DNS leads, with the addresses it found", async () => {
    renderAt(
      "/domains",
      api([
        said("here.example.com", certificate(CertificateState.ISSUED, "", 61), {
          state: DomainCheckState.POINTS_HERE,
          found: ["198.51.100.7"],
        }),
        said("proxied.example.com", certificate(CertificateState.NONE), {
          state: DomainCheckState.ELSEWHERE,
          found: ["203.0.113.10"],
          proxied: true,
        }),
        said("new.example.com", certificate(CertificateState.PENDING), { state: DomainCheckState.NO_RECORD }),
        said("away.example.com", certificate(CertificateState.PENDING), {
          state: DomainCheckState.ELSEWHERE,
          found: ["203.0.113.9"],
        }),
      ]),
    );
    const table = await screen.findByRole("table", { name: "Domains" });
    expect(within(table).getByRole("columnheader", { name: "DNS" })).toBeVisible();
    expect(await rowOf(/here\.example\.com/)).toHaveTextContent("Points here198.51.100.7");
    expect(await rowOf(/proxied\.example\.com/)).toHaveTextContent("Proxied by Cloudflare203.0.113.10");
    expect(await rowOf(/new\.example\.com/)).toHaveTextContent("No record yet");
    expect(await rowOf(/away\.example\.com/)).toHaveTextContent("Points elsewhere203.0.113.9");
  });

  it("says beside the list how the certificates stand, and which runs out first", async () => {
    renderAt(
      "/domains",
      api([
        said("soon.example.com", certificate(CertificateState.ISSUED, "", 2)),
        said("late.example.com", certificate(CertificateState.ISSUED, "", 61)),
        said("new.example.com", certificate(CertificateState.PENDING)),
      ]),
    );
    const panel = await screen.findByRole("region", { name: "Certificates" });
    expect(panel).toHaveTextContent("Renewed automatically");
    expect(panel).toHaveTextContent("Runs out firstsoon.example.com in 2 days");
    expect(panel).toHaveTextContent("Valid2");
    expect(panel).toHaveTextContent("Issuing1");
    expect(panel).not.toHaveTextContent("Failed");
  });

  it("reads every row's DNS in one list as the page opens, and a row's in full on Check now", async () => {
    const user = userEvent.setup();
    const asked: { domain: string; projectId: string }[] = [];
    let readAll = 0;
    const domains = [aDomain({ name: "app.example.com", certificate: issued })];
    renderAt(
      "/domains",
      api(domains, {
        more: {
          domains: {
            listDomains: (req) => {
              if (!req.readDns) return { domains };
              readAll++;
              return { domains: domains.map((d) => ({ ...d, dns: { state: DomainCheckState.NO_RECORD, found: [] } })) };
            },
            checkDomain: (req) => {
              asked.push({ domain: req.domain, projectId: req.projectId });
              return { check: { state: DomainCheckState.POINTS_HERE, found: [] } };
            },
          },
        },
      }),
    );
    const row = await rowOf(/app\.example\.com/);
    await waitFor(() => expect(row).toHaveTextContent("No record yet"));
    // One list for the page, and no check per row (the review's B-M2).
    expect(readAll).toBe(1);
    expect(asked).toEqual([]);
    await user.click(within(row).getByRole("button", { name: "Check DNS for app.example.com now" }));
    await waitFor(() => expect(row).toHaveTextContent("Points here"));
    expect(asked).toEqual([{ domain: "app.example.com", projectId: "prj_1" }]);
  });

  it("says what Dockwell published at Cloudflare is gone, and puts it back as the routes are", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const publish = { way: RouteWay.SERVER_TUNNEL, tunnel: "tun_1", provider: "cloudflare" };
    const domains = [
      {
        ...aDomain({
          name: "wiki.example.com",
          certificate: certificate(CertificateState.NONE),
          route: { tls: "off", trustedProxies: ["127.0.0.1"], publish },
        }),
        published: [
          {
            name: "wiki.example.com",
            way: RouteWay.SERVER_TUNNEL,
            tunnel: "web-1",
            state: PublishedState.GONE_FROM_TUNNEL,
          },
        ],
      },
    ];
    renderAt(
      "/domains",
      api(domains, {
        more: {
          changes: {
            watchChange: feed<WatchChangeResponse>().stream,
            discardChange: () => ({}),
            proposeChange: (req) => {
              edits.push(...req.edits);
              return { change: webPlanned() };
            },
          },
        },
      }),
    );
    const row = await rowOf(/wiki\.example\.com/);
    expect(row).toHaveTextContent("Not in the tunnel any more");
    await user.click(within(row).getByRole("button", { name: "Put wiki.example.com back at Cloudflare" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({
      domain: "wiki.example.com",
      service: "web",
      tls: "off",
      trustedProxies: ["127.0.0.1"],
      publish,
    });
  });

  it("shows HTTPS that ends in front as neither good nor bad, and renews nothing it has no certificate for", async () => {
    renderAt(
      "/domains",
      api([aDomain({ name: "t.example.com", certificate: certificate(CertificateState.NONE), route: { tls: "off" } })]),
    );
    const row = await rowOf(/t\.example\.com/);
    expect(row).toHaveTextContent("HTTPS ends in front");
    expect(row.querySelector(".dw-tone-healthy")).toBeNull();
    const panel = await screen.findByRole("region", { name: "Certificates" });
    expect(panel).toHaveTextContent("HTTPS ends in front1");
    expect(panel).not.toHaveTextContent("Renewed automatically");
  });

  it("counts every domain once, whatever the filters show, so the panel stays put", async () => {
    const user = userEvent.setup();
    renderAt(
      "/domains",
      api([
        said("soon.example.com", certificate(CertificateState.ISSUED, "", 2)),
        said("new.example.com", certificate(CertificateState.PENDING)),
        aDomain({
          name: "far.example.com",
          certificate: certificate(CertificateState.ISSUED, "", 61),
          servers: [{ serverId: "srv_2", serverName: "hz-2", stale: true }],
        }),
      ]),
    );
    const panel = await screen.findByRole("region", { name: "Certificates" });
    const stands = () => {
      expect(panel).toHaveTextContent("Valid1");
      expect(panel).toHaveTextContent("Issuing1");
      // Nobody can say how a domain stands whose server isn't connected, and it still counts.
      expect(panel).toHaveTextContent("Server down1");
    };
    stands();
    await user.type(screen.getByRole("searchbox", { name: "Filter domains" }), "nothing-like-this");
    expect(await screen.findByText("Nothing matches")).toBeVisible();
    expect(screen.getByRole("region", { name: "Certificates" })).toBe(panel);
    stands();
  });

  it("takes the DNS a name has on each of its servers at its worst", async () => {
    const { dnsOf } = await import("./dns");
    const on = (state: DomainCheckState, proxied = false) => ({ status: { dns: { state, proxied, found: [] } } });
    const domain = aDomain({
      name: "two.example.com",
      servers: [on(DomainCheckState.POINTS_HERE), on(DomainCheckState.ELSEWHERE)],
    });
    expect(dnsOf(domain as never)?.state).toBe(DomainCheckState.ELSEWHERE);
  });
});

describe("filtering the list of domains", () => {
  const domains = [
    aDomain({ name: "shop.example.com", certificate: issued }),
    aDomain({ name: "bad.example.com", service: "api", certificate: certificate(CertificateState.FAILED, noRecord) }),
    aDomain({ name: "new.example.com", certificate: certificate(CertificateState.PENDING) }),
    aDomain({ name: "tun.example.com", certificate: certificate(CertificateState.NONE), route: { tls: "off" } }),
    aDomain({
      name: "far.example.com",
      certificate: issued,
      servers: [{ serverId: "srv_2", serverName: "hz-2", stale: true }],
    }),
  ];
  const shown = () =>
    screen
      .getAllByRole("row")
      .slice(1)
      .map((row) => row.querySelector(".domains-at")?.textContent);

  it("narrows by a domain's name, its app or its server, and keeps it in the URL", async () => {
    const user = userEvent.setup();
    const { router } = renderAt("/domains", api(domains, { services: [web, api_], servers: [hz1, hz2] }));
    const filter = await screen.findByRole("searchbox", { name: "Filter domains" });
    await screen.findByRole("row", { name: /shop\.example\.com/ });

    await user.type(filter, "shop");
    await waitFor(() => expect(shown()).toEqual(["shop.example.com"]));
    await waitFor(() => expect(router.state.location.search).toMatchObject({ q: "shop" }));

    await user.clear(filter);
    await user.type(filter, "api");
    await waitFor(() => expect(shown()).toEqual(["bad.example.com"]));

    await user.clear(filter);
    await user.type(filter, "HZ-2");
    await waitFor(() => expect(shown()).toEqual(["far.example.com"]));
  });

  it("narrows by the state a row is in, and keeps it in the URL", async () => {
    const user = userEvent.setup();
    const { router } = renderAt("/domains", api(domains));
    const state = await screen.findByRole("combobox", { name: "State" });
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    for (const [option, name] of [
      ["Failing", "bad.example.com"],
      ["Waiting", "new.example.com"],
      ["Serving", "shop.example.com"],
      ["Behind a tunnel or a proxy", "tun.example.com"],
      ["Server down", "far.example.com"],
    ] as const) {
      await user.selectOptions(state, option);
      await waitFor(() => expect(shown()).toEqual([name]));
    }
    expect(router.state.location.search).toMatchObject({ state: "not-connected" });
  });

  it("lists what answers anyone over plain HTTP as serving, not behind a tunnel or a proxy", async () => {
    const plain = aDomain({
      name: "plain.example.com",
      certificate: certificate(CertificateState.NONE),
      route: { tls: "off", plainForAnyone: true },
    });
    const { unmount } = renderAt("/domains?state=tunnel", api([...domains, plain]));
    await rowOf(/tun\.example\.com/);
    expect(screen.queryByRole("row", { name: /plain\.example\.com/ })).toBeNull();
    unmount();

    renderAt("/domains?state=serving", api([...domains, plain]));
    expect(await rowOf(/plain\.example\.com/)).toHaveTextContent("Plain HTTP");
    expect(shown()).toEqual(["shop.example.com", "plain.example.com"]);
  });

  it("lists a server that has gone quiet under its own word, not as waiting", async () => {
    const quiet = aDomain({ name: "quiet.example.com" });
    const connected = aServer({ id: SERVER, name: "hz-1", connectTime: longAgo });
    const more = { resources: withRoutes([{ id: "rte_quiet-example-com", updateTime: longAgo }]) };
    const { unmount } = renderAt("/domains?state=no-report", api([...domains, quiet], { servers: [connected], more }));
    expect(await rowOf(/quiet\.example\.com/)).toHaveTextContent("No report");
    expect(shown()).toEqual(["quiet.example.com"]);
    unmount();

    renderAt("/domains?state=waiting", api([...domains, quiet], { servers: [connected], more }));
    await rowOf(/new\.example\.com/);
    await waitFor(() => expect(shown()).toEqual(["new.example.com"]));
  });

  it("narrows by server, only once there's a choice of them", async () => {
    const user = userEvent.setup();
    const { unmount } = renderAt("/domains", api(domains));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    expect(screen.queryByRole("combobox", { name: "Server" })).toBeNull();
    unmount();

    renderAt("/domains", api(domains, { servers: [hz1, hz2] }));
    const server = await screen.findByRole("combobox", { name: "Server" });
    await waitFor(() => expect(within(server).getByRole("option", { name: "hz-2" })).toBeInTheDocument());
    await user.selectOptions(server, "hz-2");
    await waitFor(() => expect(shown()).toEqual(["far.example.com"]));
  });

  it("starts from what a link says, and leaves out a state it doesn't know", async () => {
    const { unmount } = renderAt("/domains?state=failing&q=bad", api(domains));
    await screen.findByRole("row", { name: /bad\.example\.com/ });
    expect(screen.getByRole("searchbox", { name: "Filter domains" })).toHaveValue("bad");
    expect(screen.getByRole("combobox", { name: "State" })).toHaveValue("failing");
    unmount();

    renderAt("/domains?state=healthy", api(domains));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    expect(screen.getByRole("combobox", { name: "State" })).toHaveValue("");
    expect(shown()).toHaveLength(5);
  });

  it("says when nothing matches, and offers the way back", async () => {
    const user = userEvent.setup();
    const { router } = renderAt("/domains?q=nothing-here", api(domains));
    expect(await screen.findByRole("heading", { name: "Nothing matches" })).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Clear the filters" }));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await waitFor(() => expect(router.state.location.search).toEqual({}));
  });
});

describe("how long what the list says stands", () => {
  /** A control plane that answers until told not to, or hangs, as a frozen one does. */
  function answering(first: ReturnType<typeof aDomain>[]) {
    const state = { domains: first, answering: true, hangs: false, reads: 0 };
    const listDomains = async (_req: unknown, ctx: { signal: AbortSignal }) => {
      state.reads += 1;
      if (state.hangs) {
        await untilAborted(ctx.signal);
        throw new ConnectError("the call was cancelled", Code.DeadlineExceeded);
      }
      if (!state.answering) throw new ConnectError("the control plane is down", Code.Unavailable);
      return { domains: state.domains };
    };
    return { state, listDomains };
  }

  const domains = [
    aDomain({ name: "good.example.com", certificate: issued }),
    aDomain({ name: "bad.example.com", certificate: certificate(CertificateState.FAILED, noRecord) }),
  ];

  /** Answers at once until told to hold, then keeps each read until let go. */
  function holding(first: ReturnType<typeof aDomain>[]) {
    const state = { hold: false, held: [] as (() => void)[] };
    const listDomains = async (_req: unknown, ctx: { signal: AbortSignal }) => {
      if (state.hold) {
        await new Promise<void>((done) => {
          state.held.push(done);
          void untilAborted(ctx.signal).then(done);
        });
      }
      if (ctx.signal.aborted) throw new ConnectError("the call was cancelled", Code.Canceled);
      return { domains: first };
    };
    return { state, listDomains };
  }

  it("says it's checking, coming back to the list, and doesn't say something failed", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = holding(domains);
    const { router } = renderAt("/domains", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days");
    await act(() => router.navigate({ to: "/activity" }));
    await vi.advanceTimersByTimeAsync(35_000);
    read.state.hold = true;
    await act(() => router.navigate({ to: "/domains" }));
    await vi.advanceTimersByTimeAsync(300);
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Checking");
    expect(screen.queryByText(/can't reach the control plane/i)).toBeNull();
    for (const done of read.state.held) done();
    await waitFor(async () => expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days"));
  });

  it("keeps its filter coming back, rather than list everything and then narrow", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = holding(domains);
    const { router } = renderAt(
      "/domains?state=failing",
      api([], { more: { domains: { listDomains: read.listDomains as never } } }),
    );
    await rowOf(/bad\.example\.com/);
    await act(() => router.navigate({ to: "/activity" }));
    await vi.advanceTimersByTimeAsync(35_000);
    read.state.hold = true;
    await act(() => router.navigate({ to: "/domains", search: { state: "failing" } }));
    await vi.advanceTimersByTimeAsync(300);
    await rowOf(/bad\.example\.com/);
    expect(screen.queryByRole("row", { name: /good\.example\.com/ })).toBeNull();
    expect(screen.getByRole("combobox", { name: "State" })).toBeEnabled();
    for (const done of read.state.held) done();
  });

  it("doesn't count a read called off by leaving as one that failed", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = holding(domains);
    const { router } = renderAt("/domains", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    await rowOf(/good\.example\.com/);
    // Away with a read under way, as a slow link makes likely.
    read.state.hold = true;
    await vi.advanceTimersByTimeAsync(11_000);
    await act(() => router.navigate({ to: "/activity" }));
    await vi.advanceTimersByTimeAsync(35_000);
    await act(() => router.navigate({ to: "/domains" }));
    await vi.advanceTimersByTimeAsync(300);
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Checking");
    expect(screen.queryByText(/can't reach the control plane/i)).toBeNull();
    for (const done of read.state.held) done();
  });

  it("still says it can't read, coming back, once that read hangs too", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = holding(domains);
    const { router } = renderAt("/domains", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    await rowOf(/good\.example\.com/);
    await act(() => router.navigate({ to: "/activity" }));
    await vi.advanceTimersByTimeAsync(35_000);
    read.state.hold = true;
    await act(() => router.navigate({ to: "/domains" }));
    await vi.advanceTimersByTimeAsync(9_000);
    await waitFor(async () => expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Unknown"));
    expect(screen.getByText(/can't reach the control plane/i)).toBeVisible();
  });

  it("says it's checking once, not each time, coming back to the same read", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = answering(domains);
    const { router } = renderAt("/domains", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    await rowOf(/good\.example\.com/);
    await act(() => router.navigate({ to: "/activity" }));
    await vi.advanceTimersByTimeAsync(35_000);
    // The last read back failed, so nobody here can say until one doesn't.
    read.state.answering = false;
    await act(() => router.navigate({ to: "/domains" }));
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Unknown");
    await act(() => router.navigate({ to: "/activity" }));
    await vi.advanceTimersByTimeAsync(5_000);
    await act(() => router.navigate({ to: "/domains" }));
    await vi.advanceTimersByTimeAsync(300);
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Unknown");
  });

  it("keeps reading once every domain serves, so one that stops says so", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = answering([aDomain({ name: "good.example.com", certificate: issued })]);
    renderAt("/domains", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days");
    read.state.domains = [
      aDomain({ name: "good.example.com", certificate: certificate(CertificateState.FAILED, noRecord) }),
    ];
    await vi.advanceTimersByTimeAsync(11_000);
    await waitFor(async () => expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Failed"));
    expect(document.querySelector(".page-lead")).toHaveTextContent("1 domain · 1 needs a look");
  });

  it("reads again as a server goes, and doesn't wait for the next read to say so", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(changed(hz1), snapshotComplete);
    const read = answering([aDomain({ name: "good.example.com", certificate: issued })]);
    renderAt(
      "/domains",
      api([], {
        more: { domains: { listDomains: read.listDomains as never }, servers: { watchServers: watch.stream } },
      }),
    );
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days");
    read.state.domains = [aDomain({ name: "good.example.com", certificate: issued, server: { stale: true } })];
    act(() => watch.push(changed(aServer({ id: SERVER, name: "hz-1", connection: Connection.UNREACHABLE }))));
    await waitFor(async () => expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Server down"));
  });

  it("reads Unknown once the panel can't read, says why once, and counts nothing as needing a look", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = answering(domains);
    const { container } = renderAt(
      "/domains",
      api([], { more: { domains: { listDomains: read.listDomains as never } } }),
    );
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days");
    expect(container.querySelector(".page-lead")).toHaveTextContent("2 domains · 1 needs a look");

    read.state.answering = false;
    await vi.advanceTimersByTimeAsync(35_000);

    // What's there holds; how it stands doesn't.
    const good = await rowOf(/good\.example\.com/);
    await waitFor(() => expect(good).toHaveTextContent("Unknown"));
    expect(good).not.toHaveTextContent("Valid");
    expect(within(good).queryByRole("link", { name: /^Open / })).toBeNull();
    expect(good.querySelector(".dw-tone-healthy")).toBeNull();
    const bad = await rowOf(/bad\.example\.com/);
    expect(bad).toHaveTextContent("Unknown");
    expect(bad).not.toHaveTextContent("Failed");
    expect(bad).not.toHaveTextContent("No DNS record");

    expect(container.querySelector(".page-lead")).toHaveTextContent("2 domains");
    expect(container.querySelector(".page-lead")).not.toHaveTextContent("look");
    expect(screen.getAllByText(/Can't reach the control plane, so your domains read Unknown/)).toHaveLength(1);
    expect(screen.getByRole("combobox", { name: "State" })).toBeDisabled();

    // Back again, it says where they stand with no help.
    read.state.answering = true;
    await vi.advanceTimersByTimeAsync(11_000);
    await waitFor(async () => expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days"));
    expect(screen.queryByText(/your domains read Unknown/)).toBeNull();
    expect(container.querySelector(".page-lead")).toHaveTextContent("2 domains · 1 needs a look");
  });

  it("gives way to Unknown when a read hangs", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = answering(domains);
    renderAt("/domains", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days");
    read.state.hangs = true;
    await vi.advanceTimersByTimeAsync(40_000);
    await waitFor(async () => expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Unknown"));
  });

  it("doesn't narrow by a state nobody can say", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = answering(domains);
    renderAt("/domains?state=failing", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    await rowOf(/bad\.example\.com/);
    expect(screen.queryByRole("row", { name: /good\.example\.com/ })).toBeNull();
    read.state.answering = false;
    await vi.advanceTimersByTimeAsync(35_000);
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Unknown");
    expect(screen.queryByRole("heading", { name: "Nothing matches" })).toBeNull();
  });

  it("keeps a filter through the moment a read back takes, as a screen back in view has", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = answering(domains);
    renderAt("/domains?state=failing", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    await rowOf(/bad\.example\.com/);
    // Nothing reads while the screen is away, so what it read is old when it's back.
    focusManager.setFocused(false);
    await vi.advanceTimersByTimeAsync(31_000);
    read.state.hangs = true;
    focusManager.setFocused(true);
    window.dispatchEvent(new Event("visibilitychange"));
    await vi.advanceTimersByTimeAsync(500);
    await waitFor(async () => expect(await rowOf(/bad\.example\.com/)).toHaveTextContent("Checking"));
    expect(screen.queryByRole("row", { name: /good\.example\.com/ })).toBeNull();
    expect(screen.getByRole("combobox", { name: "State" })).toBeEnabled();
  });

  it("says so in the browser's words when it's the browser that went offline", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const read = answering(domains);
    renderAt("/domains", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    await rowOf(/good\.example\.com/);
    read.state.answering = false;
    onlineManager.setOnline(false);
    await vi.advanceTimersByTimeAsync(35_000);
    expect(await screen.findByText(/This browser is offline, so your domains read Unknown/)).toBeVisible();
  });

  it("holds the list's place while the first read is on its way, and never calls it failed", async () => {
    // Even for a frame, as a read that hasn't begun isn't one that can't be done.
    let failed = false;
    const watching = new MutationObserver(() => {
      failed ||= document.querySelector(".page")?.textContent?.includes("Can't load the domains") ?? false;
    });
    watching.observe(document.body, { childList: true, subtree: true, characterData: true });
    const { container } = renderAt(
      "/domains",
      api([], { more: { domains: { listDomains: () => new Promise(() => {}) } } }),
    );
    expect(await screen.findByText("Loading domains")).toBeInTheDocument();
    watching.disconnect();
    expect(failed).toBe(false);
    expect(container.querySelector(".page-lead")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Add a domain" })).toBeNull();
  });

  it("says it can't load the list, and offers to try again, when it never could", async () => {
    const user = userEvent.setup();
    const read = answering(domains);
    read.state.answering = false;
    renderAt("/domains", api([], { more: { domains: { listDomains: read.listDomains as never } } }));
    const failed = await screen.findByRole("alert");
    expect(failed).toHaveTextContent("Can't load the domains");
    expect(failed).toHaveTextContent("The control plane is down.");
    read.state.answering = true;
    await user.click(within(failed).getByRole("button", { name: "Try again" }));
    expect(await rowOf(/good\.example\.com/)).toHaveTextContent("Valid for 47 days");
  });
});

describe("what needs a look comes first", () => {
  /** A list of names, in the API's order, of which those given are failing. */
  const list = (count: number, failing: readonly number[]) =>
    Array.from({ length: count }, (_, n) =>
      aDomain({
        name: `site-${String(n).padStart(3, "0")}.example.com`,
        certificate: failing.includes(n) ? certificate(CertificateState.FAILED, noRecord) : issued,
      }),
    );

  it("brings what needs a look forward from anywhere in a long list", async () => {
    renderAt("/domains", api(list(220, [5, 90, 219])));
    await rowOf(/site-219\.example\.com/);
    expect(namesShown().slice(0, 4)).toEqual([
      "site-005.example.com",
      "site-090.example.com",
      "site-219.example.com",
      "site-000.example.com",
    ]);
  });

  it("puts what needs a look, then what's on its way, then the rest", async () => {
    renderAt(
      "/domains",
      api([
        aDomain({ name: "a-fine.example.com", certificate: issued }),
        aDomain({ name: "b-new.example.com", certificate: certificate(CertificateState.PENDING) }),
        aDomain({
          name: "c-tunnel.example.com",
          certificate: certificate(CertificateState.NONE),
          route: { tls: "off" },
        }),
        aDomain({ name: "d-gone.example.com", certificate: issued, server: { stale: true } }),
        aDomain({ name: "e-bad.example.com", certificate: certificate(CertificateState.FAILED, noRecord) }),
      ]),
    );
    await rowOf(/e-bad\.example\.com/);
    expect(namesShown()).toEqual([
      "d-gone.example.com",
      "e-bad.example.com",
      "b-new.example.com",
      "a-fine.example.com",
      "c-tunnel.example.com",
    ]);
  });

  it("holds each in its place as things change, and offers to bring up what went wrong", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    let domains = list(4, [2]);
    const { container } = renderAt("/domains", api([], { more: { domains: { listDomains: () => ({ domains }) } } }));
    await rowOf(/site-002\.example\.com/);
    const order = ["site-002", "site-000", "site-001", "site-003"].map((n) => `${n}.example.com`);
    expect(namesShown()).toEqual(order);
    expect(screen.queryByRole("button", { name: "Show them first" })).toBeNull();

    // Another goes wrong, and the first comes right, while someone's looking.
    domains = list(4, [0, 3]);
    await vi.advanceTimersByTimeAsync(11_000);
    await waitFor(async () => expect(await rowOf(/site-003/)).toHaveTextContent("Failed"));
    expect(namesShown()).toEqual(order);
    const first = screen.getByRole("button", { name: "Show them first" });
    await waitFor(() =>
      expect(container.querySelector('.apps-section [aria-live="polite"]')).toHaveTextContent(
        "2 need a look. Show them first puts them at the top of the list.",
      ),
    );

    await user.click(first);
    await waitFor(() =>
      expect(namesShown()).toEqual(["site-000", "site-003", "site-001", "site-002"].map((n) => `${n}.example.com`)),
    );
    expect(screen.queryByRole("button", { name: "Show them first" })).toBeNull();
  });

  it("puts a domain that's new where you'll see it, moving nothing else", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let domains = list(3, []);
    renderAt("/domains", api([], { more: { domains: { listDomains: () => ({ domains }) } } }));
    await rowOf(/site-002\.example\.com/);
    domains = [...list(3, []), aDomain({ name: "zz-new.example.com", certificate: issued })];
    await vi.advanceTimersByTimeAsync(11_000);
    await rowOf(/zz-new\.example\.com/);
    expect(namesShown()).toEqual([
      "zz-new.example.com",
      "site-000.example.com",
      "site-001.example.com",
      "site-002.example.com",
    ]);
  });

  it("holds its order while nothing can be read, and offers nothing it can't back", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let fails = false;
    const domains = list(3, [2]);
    renderAt(
      "/domains",
      api([], {
        more: {
          domains: {
            listDomains: () => {
              if (fails) throw new ConnectError("the control plane is down", Code.Unavailable);
              return { domains };
            },
          },
        },
      }),
    );
    await rowOf(/site-002\.example\.com/);
    const order = namesShown();
    fails = true;
    await vi.advanceTimersByTimeAsync(35_000);
    await waitFor(async () => expect(await rowOf(/site-002/)).toHaveTextContent("Unknown"));
    expect(namesShown()).toEqual(order);
    expect(screen.queryByRole("button", { name: "Show them first" })).toBeNull();
  });

  it("goes by a server that went quiet too, as that needs a look", async () => {
    const connected = aServer({ id: SERVER, name: "hz-1", connectTime: longAgo });
    renderAt(
      "/domains",
      api([aDomain({ name: "a.example.com", certificate: issued }), aDomain({ name: "quiet.example.com" })], {
        servers: [connected],
        more: { resources: withRoutes([{ id: "rte_quiet-example-com", updateTime: longAgo }]) },
      }),
    );
    await waitFor(() => expect(namesShown()).toEqual(["quiet.example.com", "a.example.com"]));
  });
});

describe("adding a domain from the list", () => {
  const changes = (edits: ProposeChangeRequest["edits"]): Api["changes"] => ({
    watchChange: feed<WatchChangeResponse>().stream,
    discardChange: () => ({}),
    proposeChange: (req) => {
      edits.push(...req.edits);
      return { change: webPlanned() };
    },
  });
  const onTwo = (service: string) =>
    anApp(
      service,
      "nginx:1.5",
      {},
      {
        deployments: [
          { serverId: SERVER, serverName: "hz-1" },
          { serverId: "srv_2", serverName: "hz-2" },
        ],
      },
    );
  const some = [aDomain({ name: "shop.example.com", certificate: issued })];

  it("picks the port from the app's own, and lands on the app once its domain is added", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const watch = feed<WatchChangeResponse>();
    const { router } = renderAt(
      "/domains",
      api(some, {
        services: [web, api_],
        more: {
          changes: {
            ...changes(edits),
            watchChange: watch.stream,
            applyChange: () => ({ change: moved(webPlanned(), { state: ChangeState.APPLYING }) }),
          },
        },
      }),
    );
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    await user.selectOptions(within(sheet).getByRole("combobox", { name: "App" }), "api");
    await user.type(within(sheet).getByLabelText("Domain"), "app.example.com");
    // The port is picked from what the app listens on, with another one a choice away.
    const port = within(sheet).getByRole("combobox", { name: "Port in the app" });
    expect(port).toHaveValue("3000");
    expect(
      within(port)
        .getAllByRole("option")
        .map((o) => o.textContent),
    ).toEqual(["3000", "Another port"]);
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    const plan = await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({ domain: "app.example.com", service: "api", port: 3000 });
    await user.click(within(plan).getByRole("button", { name: /Apply plan/ }));
    act(() => watch.push(watched(moved(webPlanned(), { state: ChangeState.APPLIED }))));
    await user.click(await screen.findByRole("button", { name: /^Done/ }));
    await waitFor(() => expect(router.state.location.pathname).toBe(`/apps/${api_.id}`));
  });

  it("redirects a domain that belongs to no app to a URL, permanently and keeping the path unless asked", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt("/domains", api(some, { services: [web, api_], more: { changes: changes(edits) } }));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    await user.click(within(sheet).getByRole("radio", { name: /^A URL/ }));
    // Still "Add a domain": it's for no app now.
    expect(screen.getByRole("dialog", { name: "Add a domain" })).toBe(sheet);
    expect(within(sheet).queryByRole("combobox", { name: "App" })).toBeNull();
    expect(within(sheet).queryByLabelText("Port in the app")).toBeNull();
    await user.type(within(sheet).getByLabelText("Domain"), "old-shop.example.net");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    expect(within(sheet).getByLabelText("Redirect to")).toHaveAccessibleDescription(
      "Give the address it sends to, such as https://example.org.",
    );
    expect(edits).toHaveLength(0);
    await user.type(within(sheet).getByLabelText("Redirect to"), "https://shop.example.com");
    await user.click(within(sheet).getByRole("button", { name: /^Redirect/ }));
    await user.click(within(sheet).getByRole("checkbox", { name: /For a while/ }));
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.resource).toMatchObject({ kind: "route", scope: ENV, name: "old-shop-example-net" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({
      domain: "old-shop.example.net",
      redirect: { to: "https://shop.example.com", temporary: true, dropPath: false },
    });
    expect(edits[0]?.spec?.kind.value).not.toHaveProperty("service", "api");
  });

  it("writes the address a redirect sends to as the server takes it, and puts a refusal of it at its field", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    let refuse = "";
    renderAt(
      "/domains",
      api(some, {
        services: [web, api_],
        more: {
          changes: {
            ...changes(edits),
            proposeChange: (req) => {
              edits.push(...req.edits);
              if (refuse) {
                const err = new ConnectError(refuse, Code.InvalidArgument);
                err.metadata.set("Dockwell-Error", "invalid");
                throw err;
              }
              return { change: webPlanned() };
            },
          },
        },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    await user.click(within(sheet).getByRole("radio", { name: /^A URL/ }));
    await user.type(within(sheet).getByRole("textbox", { name: "Domain" }), "old-shop.example.net");
    refuse =
      "old-shop.example.net redirects to https://xn--bcher-kva.example/shop?a=1, which has a query, and keeps each request's path and query after it, which can't follow a query. Leave the query out, or send every request to it as it is with drop_path";
    const to = within(sheet).getByLabelText("Redirect to");
    await user.type(to, "Bücher.example/shop?a=1");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    // https:// and the xn-- form are the form's to add, and what's sent is what the field shows.
    await waitFor(() => expect(to).toHaveValue("https://xn--bcher-kva.example/shop?a=1"));
    expect(edits[0]?.spec?.kind.value).toMatchObject({ redirect: { to: "https://xn--bcher-kva.example/shop?a=1" } });
    await waitFor(() => expect(to).toHaveAccessibleDescription(/which has a query/));
    expect(within(sheet).getByRole("textbox", { name: "Domain" })).not.toHaveAccessibleDescription(/which has a query/);
    // A domain and its port is no scheme.
    refuse = "";
    await user.clear(to);
    await user.type(to, "example.org:8443");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits.at(-1)?.spec?.kind.value).toMatchObject({ redirect: { to: "https://example.org:8443" } });
  });

  it("leaves what isn't an address a browser goes to for the form to refuse", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt("/domains", api(some, { services: [web, api_], more: { changes: changes(edits) } }));
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    await user.click(within(sheet).getByRole("radio", { name: /^A URL/ }));
    await user.type(within(sheet).getByRole("textbox", { name: "Domain" }), "old-shop.example.net");
    for (const typed of ["javascript:alert(1)", "//evil.example", "https:/evil.example", "ftp://example.org"]) {
      const to = within(sheet).getByLabelText("Redirect to");
      await user.clear(to);
      await user.type(to, typed);
      await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
      expect(to).toHaveAccessibleDescription("Give the address it sends to, such as https://example.org.");
    }
    expect(edits).toHaveLength(0);
  });

  it("also answers on www, redirecting it to the domain, when its DNS answers alike", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt(
      "/domains",
      api(some, {
        services: [web, api_],
        more: {
          changes: changes(edits),
          domains: {
            listDomains: () => ({ domains: some }),
            checkDomain: (req) => ({
              check: { domain: req.domain, state: DomainCheckState.POINTS_HERE, found: ["203.0.113.50"] },
              companion: "www.example.org",
              companionCheck: {
                check: { domain: "www.example.org", state: DomainCheckState.POINTS_HERE, found: ["203.0.113.50"] },
                answersAlike: true,
              },
            }),
          },
        },
      }),
    );
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    await user.selectOptions(within(sheet).getByRole("combobox", { name: "App" }), "api");
    await user.type(within(sheet).getByLabelText("Domain"), "example.org");
    const www = await within(sheet).findByRole("checkbox", { name: "Also answer on www.example.org" });
    await waitFor(() => expect(www).toBeChecked());
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits).toHaveLength(2);
    expect(edits[1]?.resource).toMatchObject({ kind: "route", scope: ENV, name: "www-example-org" });
    expect(edits[1]?.spec?.kind.value).toMatchObject({
      domain: "www.example.org",
      redirect: { to: "https://example.org" },
    });
  });

  it("names www's redirect afresh, so a route that took www since the check is refused rather than taken over", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    // The list has a route for www.example.org that CheckDomain's answer is too old to know of.
    const since = [...some, aDomain({ name: "www.example.org", certificate: issued })];
    renderAt(
      "/domains",
      api(since, {
        services: [web, api_],
        more: {
          changes: changes(edits),
          domains: {
            listDomains: () => ({ domains: since }),
            checkDomain: (req) => ({
              check: { domain: req.domain, state: DomainCheckState.POINTS_HERE, found: ["203.0.113.50"] },
              companion: "www.example.org",
              companionCheck: {
                check: { domain: "www.example.org", state: DomainCheckState.POINTS_HERE, found: ["203.0.113.50"] },
                answersAlike: true,
              },
            }),
          },
        },
      }),
    );
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    await user.selectOptions(within(sheet).getByRole("combobox", { name: "App" }), "api");
    await user.type(within(sheet).getByRole("textbox", { name: "Domain" }), "example.org");
    const www = await within(sheet).findByRole("checkbox", { name: "Also answer on www.example.org" });
    await waitFor(() => expect(www).toBeChecked());
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    // A name of its own: proposing it adds a route, which the server's check of who holds www refuses.
    expect(edits[1]?.resource).toMatchObject({ kind: "route", scope: ENV, name: "www-example-org-2" });
    expect(edits[1]?.spec?.kind.value).toMatchObject({
      domain: "www.example.org",
      redirect: { to: "https://example.org" },
    });
  });

  it("redirects to a URL from the server its field shows, on a fleet of two", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const hz2 = { ...hz1, id: "srv_2", name: "hz-2" };
    renderAt("/domains", api(some, { services: [web, api_], servers: [hz1, hz2], more: { changes: changes(edits) } }));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    await user.click(within(sheet).getByRole("radio", { name: /^A URL/ }));
    await user.type(within(sheet).getByRole("textbox", { name: "Domain" }), "old-shop.example.net");
    await user.type(within(sheet).getByRole("textbox", { name: "Redirect to" }), "https://shop.example.com");
    const pick = within(sheet).getByRole("combobox", { name: "Server" });
    await waitFor(() => expect(pick).toHaveValue(hz1.id));
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.servers).toEqual([hz1.id]);
  });

  describe("where www is served already", () => {
    const heldWww = (held: ReturnType<typeof aDomain>, heldFor: string) =>
      api([...some, held], {
        services: [web, api_],
        more: {
          domains: {
            listDomains: () => ({ domains: [...some, held] }),
            checkDomain: (req) => ({
              check: { domain: req.domain, state: DomainCheckState.POINTS_HERE, found: ["203.0.113.50"] },
              companion: "www.example.org",
              companionCheck: {
                check: { domain: "www.example.org", state: DomainCheckState.POINTS_HERE, found: ["203.0.113.50"] },
                answersAlike: true,
                heldBy: "default",
                heldByEnvironmentId: ENV,
                heldFor,
              },
            }),
          },
        },
      });
    const open = async (user: ReturnType<typeof userEvent.setup>) => {
      await screen.findByRole("row", { name: /shop\.example\.com/ });
      await user.click(await screen.findByRole("button", { name: "Add a domain" }));
      const sheet = await screen.findByRole("dialog", { name: /^Add a domain/ });
      await user.selectOptions(within(sheet).getByRole("combobox", { name: "App" }), "api");
      await user.type(within(sheet).getByRole("textbox", { name: "Domain" }), "example.org");
      return sheet;
    };

    it("never takes over www another app of the environment serves: the box is off, with who serves it", async () => {
      const user = userEvent.setup();
      const edits: ProposeChangeRequest["edits"] = [];
      renderAt("/domains", {
        ...heldWww(aDomain({ name: "www.example.org", service: "web", certificate: issued }), "the app web"),
        changes: changes(edits),
      });
      const sheet = await open(user);
      expect(await within(sheet).findByText("www.example.org is served by the app web here")).toBeVisible();
      const www = within(sheet).getByRole("checkbox", { name: "Also answer on www.example.org" });
      expect(www).toBeDisabled();
      expect(www).not.toBeChecked();
      await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
      await screen.findByRole("dialog", { name: "Review plan" });
      expect(edits).toHaveLength(1);
    });

    it("says www redirects here already, and adds nothing", async () => {
      const user = userEvent.setup();
      const edits: ProposeChangeRequest["edits"] = [];
      const redirecting = aDomain({
        name: "www.example.org",
        route: { service: "", port: 0, redirect: { to: "https://example.org", temporary: false, dropPath: false } },
      });
      renderAt("/domains", { ...heldWww(redirecting, "a redirect to example.org"), changes: changes(edits) });
      const sheet = await open(user);
      expect(await within(sheet).findByText("www.example.org redirects here already")).toBeVisible();
      expect(within(sheet).getByRole("checkbox", { name: "Also answer on www.example.org" })).not.toBeChecked();
      await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
      await screen.findByRole("dialog", { name: "Review plan" });
      expect(edits).toHaveLength(1);
    });
  });

  it("asks for the app, once there's a choice, and refuses to guess", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt("/domains", api(some, { services: [web, api_], more: { changes: changes(edits) } }));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });

    const app = within(sheet).getByRole("combobox", { name: "App" });
    expect(app).toHaveValue("");
    expect(
      within(app)
        .getAllByRole("option")
        .map((o) => o.textContent),
    ).toEqual(["Choose an app", "api", "web"]);

    await user.type(within(sheet).getByLabelText("Domain"), "app.example.com");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    expect(app).toHaveAccessibleDescription("Choose the app this domain reaches.");
    await waitFor(() => expect(app).toHaveFocus());
    expect(edits).toHaveLength(0);

    await user.selectOptions(app, "api");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.resource).toMatchObject({ kind: "route", scope: ENV, name: "app-example-com" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({ domain: "app.example.com", service: "api", port: 3000 });
  });

  it("starts from what the app it's for would, until you say otherwise", async () => {
    const user = userEvent.setup();
    const onServer = anApp("host", "nginx:1.5", { hostNetwork: true });
    renderAt("/domains", api(some, { services: [web, api_, onServer] }));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    const app = within(sheet).getByRole("combobox", { name: "App" });

    await user.selectOptions(app, "api");
    expect(within(sheet).getByLabelText("Port in the app")).toHaveValue("3000");
    await user.selectOptions(app, "web");
    expect(within(sheet).getByLabelText("Port in the app")).toHaveValue("80");
    await user.selectOptions(app, "host");
    expect(within(sheet).getByLabelText("Port on the server")).toHaveValue("");

    await user.type(within(sheet).getByLabelText("Port on the server"), "9000");
    await user.selectOptions(app, "api");
    expect(within(sheet).getByLabelText("Port in the app")).toHaveValue("9000");
  });

  it("offers the servers of the app you chose", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const both = onTwo("both");
    renderAt("/domains", api(some, { services: [web, both], more: { changes: changes(edits) } }));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    expect(within(sheet).queryByRole("combobox", { name: "Server" })).toBeNull();

    await user.selectOptions(within(sheet).getByRole("combobox", { name: "App" }), "both");
    await user.selectOptions(within(sheet).getByRole("combobox", { name: "Server" }), "hz-2");
    await user.type(within(sheet).getByLabelText("Domain"), "app.example.com");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.servers).toEqual(["srv_2"]);
  });

  it("names apps by their environment where the same name is in two", async () => {
    const user = userEvent.setup();
    const staging = anApp(
      "web",
      "nginx:1.5",
      {},
      { id: "svc_web_staging", resource: { kind: "service", scope: "env_stage", name: "web" } },
    );
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt(
      "/domains",
      api(some, {
        services: [web, staging],
        more: { changes: changes(edits), resources: projectPlaces("prod", "stage") },
      }),
    );
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain" });
    const app = within(sheet).getByRole("combobox", { name: "App" });
    await waitFor(() =>
      expect(
        within(app)
          .getAllByRole("option")
          .map((o) => o.textContent),
      ).toEqual(["Choose an app", "web (prod)", "web (stage)"]),
    );
    await user.selectOptions(app, "web (stage)");
    await user.type(within(sheet).getByLabelText("Domain"), "app.example.com");
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.resource).toMatchObject({ scope: "env_stage" });
  });

  it("needs no choice with one app", async () => {
    const user = userEvent.setup();
    renderAt("/domains", api(some));
    await screen.findByRole("row", { name: /shop\.example\.com/ });
    await user.click(await screen.findByRole("button", { name: "Add a domain" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a domain to web" });
    expect(within(sheet).queryByRole("combobox", { name: "App" })).toBeNull();
    expect(within(sheet).getByLabelText("Port in the app")).toHaveValue("80");
  });

  it("invites the first domain, with one primary button", async () => {
    const { container } = renderAt("/domains", api([]));
    expect(await screen.findByRole("heading", { name: "No domains yet" })).toBeVisible();
    await screen.findByRole("button", { name: "Add a domain" });
    expect(screen.getAllByRole("button", { name: "Add a domain" })).toHaveLength(1);
    expect(screen.queryByRole("searchbox", { name: "Filter domains" })).toBeNull();
    await expectAccessible(container);
  });

  it("asks for an app first when there's none to send a domain to", async () => {
    renderAt("/domains", api([], { services: [] }));
    expect(await screen.findByRole("heading", { name: "No domains yet" })).toBeVisible();
    expect(await screen.findByRole("link", { name: "New app" })).toHaveAttribute("href", "/apps/new");
    expect(screen.queryByRole("button", { name: "Add a domain" })).toBeNull();
  });

  it("doesn't say there are no apps when it couldn't read them", async () => {
    renderAt(
      "/domains",
      api([], {
        more: {
          services: {
            listServices: () => {
              throw new ConnectError("the control plane is down", Code.Unavailable);
            },
          },
        },
      }),
    );
    expect(await screen.findByText("Can't read your apps")).toBeVisible();
    expect(screen.getByRole("heading", { name: "No domains yet" })).toBeVisible();
    expect(screen.queryByText(/run one first/)).toBeNull();
    expect(screen.queryByRole("link", { name: "New app" })).toBeNull();
  });

  it("says when it can't read the apps, and goes on listing the domains", async () => {
    let answers = false;
    const user = userEvent.setup();
    renderAt(
      "/domains",
      api(some, {
        more: {
          services: {
            listServices: () => {
              if (!answers) throw new ConnectError("the control plane is down", Code.Unavailable);
              return { services: [web] };
            },
          },
        },
      }),
    );
    const row = await rowOf(/shop\.example\.com/);
    expect(await screen.findByText("Can't read your apps")).toBeVisible();
    expect(within(row).queryByRole("link", { name: "web" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add a domain" })).toBeNull();
    answers = true;
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await within(await rowOf(/shop\.example\.com/)).findByRole("link", { name: "web" })).toBeVisible();
  });
});

describe("the list of domains on a phone", () => {
  it("names each row's environment, and its servers, so two apps of a name read apart", async () => {
    onPhone();
    const staging = anApp(
      "web",
      "nginx:1.5",
      {},
      { id: "svc_web_staging", resource: { kind: "service", scope: "env_staging", name: "web" } },
    );
    renderAt(
      "/domains",
      api(
        [
          aDomain({ name: "prod.example.com", certificate: issued }),
          aDomain({ name: "staging.example.com", certificate: issued, environment: "env_staging" }),
        ],
        { services: [web, staging], servers: [hz1, hz2], more: { resources: places("staging") } },
      ),
    );
    const prod = await screen.findByRole("link", { name: /^prod\.example\.com/ });
    await waitFor(() => expect(prod).toHaveTextContent("hz-1 · production"));
    expect(screen.getByRole("link", { name: /^staging\.example\.com/ })).toHaveTextContent("hz-1 · staging");
  });

  it("says where each name's DNS leads under what it reaches, and nothing before a server has read it", async () => {
    onPhone();
    const on = (name: string, dns?: object) =>
      aDomain({ name, server: { status: { domain: name, certificate: issued, ...(dns ? { dns } : {}) } } });
    renderAt(
      "/domains",
      api([
        on("here.example.com", { state: DomainCheckState.POINTS_HERE, found: ["198.51.100.7"] }),
        on("away.example.com", { state: DomainCheckState.ELSEWHERE, found: ["203.0.113.9"] }),
        on("unread.example.com"),
      ]),
    );
    expect(await screen.findByRole("link", { name: /^here\.example\.com/ })).toHaveTextContent(
      "Points here · 198.51.100.7",
    );
    expect(screen.getByRole("link", { name: /^away\.example\.com/ })).toHaveTextContent(
      "Points elsewhere · 203.0.113.9",
    );
    expect(screen.getByRole("link", { name: /^unread\.example\.com/ })).not.toHaveTextContent("Not read yet");
  });

  it("keeps a fleet domain's server names as words inside the row's own link, which a link can't nest in", async () => {
    onPhone();
    const partial = { ...aDomain({ name: "app.example.com", certificate: issued }), fleet: true };
    renderAt("/domains", api([partial], { servers: [hz1, hz2], more: { resources: places("staging") } }));
    const row = await screen.findByRole("link", { name: /^app\.example\.com/ });
    await waitFor(() => expect(row).toHaveTextContent("hz-1"));
    // A tap on the row opens its app: a server link inside it would take the tap.
    expect(row.querySelector("a")).toBeNull();
  });

  it("clips neither what a row reaches nor where", async () => {
    onPhone();
    const name = "a-service-with-a-name-long-enough-to-wrap-on-a-phone";
    const long = anApp(name, "nginx:1.5");
    const { container } = renderAt(
      "/domains",
      api([aDomain({ name: "app.example.com", service: name, certificate: issued })], { services: [long] }),
    );
    await screen.findByRole("link", { name: /^app\.example\.com/ });
    expect(container.querySelector(".domains-phone-target")).toHaveTextContent(name);
    // That class is the one that clips on an app's row.
    expect(container.querySelector(".domains-phone .apps-phone-image")).toBeNull();
  });

  it("stacks each row, leads to the app, and keeps the note's own link out of the row's", async () => {
    onPhone();
    const { container } = renderAt(
      "/domains",
      api([
        aDomain({ name: "good.example.com", certificate: issued }),
        aDomain({ name: "bad.example.com", certificate: certificate(CertificateState.FAILED, noRecord) }),
        aDomain({ name: "gone.example.com", certificate: issued, server: { stale: true } }),
      ]),
    );
    const row = await screen.findByRole("link", { name: /^good\.example\.com/ });
    expect(row).toHaveAttribute("href", "/apps/svc_web");
    expect(row).toHaveTextContent("Valid for 47 days");
    expect(screen.getByRole("link", { name: "Open good.example.com" })).toHaveAttribute(
      "href",
      "https://good.example.com",
    );
    expect(screen.getByText(noRecord)).toBeVisible();
    const check = screen.getByRole("link", { name: "Check its page" });
    expect(check.parentElement?.closest("a")).toBeNull();
    // A phone's back, its way to the form, and how many, where the title's line would be.
    expect(screen.getByRole("link", { name: "Back" })).toHaveAttribute("href", "/more");
    expect(screen.getByRole("button", { name: "Add a domain" })).toBeVisible();
    expect(screen.getByRole("heading", { level: 2 })).toHaveTextContent("3 domains");
    await expectAccessible(container);
  });
});

describe("who gets in to a route (ADR 0087)", () => {
  /** The API, with your session seen from address, and what a change proposes kept. */
  function privateApi(
    domains: ReturnType<typeof aDomain>[],
    address: string,
    edits: ProposeChangeRequest["edits"],
  ): Api {
    return api(domains, {
      more: {
        auth: { listSessions: () => ({ sessions: [{ id: "ses_1", address, current: true }] }) },
        changes: {
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: () => ({}),
          proposeChange: (req) => {
            edits.push(...req.edits);
            return { change: webPlanned() };
          },
        },
      },
    });
  }

  it("offers your own address first, says what a stranger gets now, and plans the list for the whole route", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt(
      "/domains",
      privateApi(
        [
          aDomain({
            name: "app.example.com",
            certificate: issued,
            route: { trustedProxies: [], publish: { way: RouteWay.OWN_HTTPS, provider: "cloudflare" } },
          }),
        ],
        "198.51.100.23",
        edits,
      ),
    );
    const row = await rowOf(/app\.example\.com/);
    await user.click(within(row).getByRole("button", { name: "Make app.example.com private" }));
    const sheet = await screen.findByRole("dialog", { name: "Make app.example.com private" });
    const list = within(sheet).getByRole("list", { name: "Addresses let in" });
    await waitFor(() => expect(list).toHaveTextContent("198.51.100.23you"));
    expect(sheet).toHaveTextContent("Now anyone who reaches it gets in");
    expect(sheet).toHaveTextContent("Once applied, a stranger gets 403 Forbidden");
    expect(within(sheet).getByRole("checkbox", { name: "Ask for a password" })).not.toBeChecked();
    await expectAccessible(document.body);

    // An empty list says what to do, and goes no further; your address comes back in a click.
    await user.click(within(sheet).getByRole("button", { name: "Take 198.51.100.23 off the list" }));
    expect(sheet).toHaveTextContent("Add an address, or turn the list off.");
    expect(within(sheet).getByRole("button", { name: /Review plan/ })).toBeDisabled();
    await user.click(within(sheet).getByRole("button", { name: "Add your address, 198.51.100.23" }));
    expect(list).toHaveTextContent("198.51.100.23you");

    // What you type has to look like an address, and goes on the list.
    const add = within(sheet).getByLabelText("Add an address or a range");
    await user.type(add, "example.com{Enter}");
    expect(add).toHaveAccessibleDescription(/Write an address or a range/);
    await user.clear(add);
    await user.type(add, "2001:db8::/64{Enter}");
    expect(list).toHaveTextContent("2001:db8::/64");

    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.resource).toMatchObject({ kind: "route", scope: ENV, name: "app-example-com" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({
      domain: "app.example.com",
      service: "web",
      port: 80,
      access: { allow: ["198.51.100.23", "2001:db8::/64"], users: [] },
    });
    // It stays on the server it runs on, and as open or held as it was.
    expect(edits[0]?.servers).toEqual([SERVER]);
    expect(edits[0]?.spec?.kind.value).toMatchObject({ held: false });
    // How it's published at Cloudflare stays, or the plan would take its records away.
    expect(edits[0]?.spec?.kind.value).toMatchObject({ publish: { way: RouteWay.OWN_HTTPS, provider: "cloudflare" } });
  });

  it("asks for a password Dockwell makes, shown once, through the SSH tunnel where your address can't be offered", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt(
      "/domains?private=rte_app-example-com",
      privateApi([aDomain({ name: "app.example.com", certificate: issued })], "127.0.0.1", edits),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make app.example.com private" });
    await waitFor(() => expect(within(sheet).getByRole("checkbox", { name: "Ask for a password" })).toBeChecked());
    expect(within(sheet).getByRole("checkbox", { name: "Only these addresses" })).not.toBeChecked();
    const password = sheet.querySelector(".private-password-value")?.textContent ?? "";
    expect(password).toMatch(/^[A-HJ-NP-Za-km-z2-9]{24}$/);
    expect(within(sheet).getByRole("button", { name: "Copy the password" })).toBeVisible();
    // Nothing goes on until you've kept it, as it isn't shown again.
    const review = within(sheet).getByRole("button", { name: /Review plan/ });
    expect(review).toBeDisabled();
    await user.click(within(sheet).getByRole("checkbox", { name: "I've kept a copy of the password" }));
    await user.click(review);
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({ access: { allow: [], users: [{ name: "admin", password }] } });
  });

  it("keeps each user's password unless you ask for a new one, says what a stranger got, and can't list addresses behind Cloudflare", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const strangers = [
      { path: "", outcome: StrangerOutcome.ASKED_FOR_PASSWORD, status: 401, said: "401 Unauthorized" },
    ];
    renderAt(
      "/domains",
      privateApi(
        [
          aDomain({
            name: "app.example.com",
            certificate: certificate(CertificateState.NONE),
            route: { tls: "off", trustedProxies: ["cloudflare"], users: ["ci", "ops"] },
            server: {
              status: { domain: "app.example.com", certificate: certificate(CertificateState.NONE), strangers },
            },
          }),
        ],
        "198.51.100.23",
        edits,
      ),
    );
    const row = await rowOf(/app\.example\.com/);
    expect(row).toHaveTextContent("Private · A stranger is asked for a password");
    await user.click(within(row).getByRole("button", { name: "Who gets in to app.example.com" }));
    const sheet = await screen.findByRole("dialog", { name: "Who gets in to app.example.com" });
    expect(within(sheet).getByRole("region", { name: "What a stranger gets" })).toHaveTextContent(
      "A stranger is asked for a password",
    );
    expect(within(sheet).getByRole("checkbox", { name: "Only these addresses" })).toBeDisabled();
    expect(sheet).toHaveTextContent("Anyone with a Cloudflare Worker can say who they are here");
    expect(sheet).toHaveTextContent("cikeeps their password");
    await user.click(within(sheet).getByRole("button", { name: "Remove ops" }));
    // Kept passwords need no copy.
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({
      tls: "off",
      trustedProxies: ["cloudflare"],
      access: { allow: [], users: [{ name: "ci", password: "" }] },
    });
  });

  it("lists the ways into the app around a private route, each with what closes it", async () => {
    const user = userEvent.setup();
    const strangers = [{ path: "", outcome: StrangerOutcome.KEPT_OUT, status: 403, said: "403 Forbidden" }];
    renderAt(
      "/domains",
      privateApi(
        [
          aDomain({
            name: "app.example.com",
            route: { allow: ["203.0.113.0/24"] },
            server: { status: { domain: "app.example.com", certificate: issued, strangers } },
          }),
          aDomain({ name: "other.example.com", certificate: issued }),
        ],
        "198.51.100.23",
        [],
      ),
    );
    const row = await rowOf(/^app\.example\.com/);
    // What the server found holds for the route, and another way in leads.
    expect(row).toHaveTextContent("Private here · open at other.example.com");
    await user.click(within(row).getByRole("button", { name: "Who gets in to app.example.com" }));
    const sheet = await screen.findByRole("dialog", { name: "Who gets in to app.example.com" });
    expect(sheet).toHaveTextContent("Other ways in let anyone reach this app");
    // Another public route to the same app opens its own sheet.
    await user.click(within(sheet).getByRole("button", { name: "Make other.example.com private too" }));
    await screen.findByRole("dialog", { name: "Make other.example.com private" });
  });

  it("names a port the app publishes to anyone, beside the row and in the sheet, with the way to its ports", async () => {
    const published = anApp("web", "nginx:1.5", {
      ports: [
        { hostPort: 8080, containerPort: 80 },
        { hostPort: 9090, containerPort: 90, hostIp: "127.0.0.1" },
      ],
    });
    renderAt(
      "/domains?private=rte_app-example-com",
      api([aDomain({ name: "app.example.com", certificate: issued, route: { users: ["ci"] } })], {
        services: [published],
        more: { auth: { listSessions: () => ({ sessions: [] }) } },
      }),
    );
    const row = await rowOf(/^app\.example\.com/);
    expect(row).toHaveTextContent("Private here · open on port 8080");
    const sheet = await screen.findByRole("dialog", { name: "Who gets in to app.example.com" });
    expect(sheet).toHaveTextContent("Port 8080 on its server");
    expect(sheet).not.toHaveTextContent("Port 9090");
    expect(within(sheet).getByRole("link", { name: "Bind it to the server alone" })).toHaveAttribute(
      "href",
      "/apps/svc_web/settings#ports",
    );
  });

  it("pairs a whole network with a password, as everyone there would get in", async () => {
    renderAt(
      "/domains?private=rte_app-example-com",
      privateApi([aDomain({ name: "app.example.com", certificate: issued })], "2001:db8:7:9::abcd", []),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make app.example.com private" });
    await waitFor(() =>
      expect(within(sheet).getByRole("list", { name: "Addresses let in" })).toHaveTextContent(
        "2001:db8:7:9::/64your network",
      ),
    );
    expect(within(sheet).getByRole("checkbox", { name: "Ask for a password" })).toBeChecked();
    expect(within(sheet).getByRole("checkbox", { name: "Only these addresses" })).toBeChecked();
  });

  it("keeps an app that isn't open yet held, as the sheet sends the whole route", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt(
      "/domains?private=rte_app-example-com",
      privateApi(
        [aDomain({ name: "app.example.com", certificate: issued, route: { held: true } })],
        "198.51.100.23",
        edits,
      ),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make app.example.com private" });
    await waitFor(() =>
      expect(within(sheet).getByRole("list", { name: "Addresses let in" })).toHaveTextContent("198.51.100.23"),
    );
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({ held: true, access: { allow: ["198.51.100.23"] } });
  });

  it("offers to move a domain whose routes run on two servers to one, before it can be private", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt(
      "/domains?private=rte_shop-example-com",
      privateApi(
        [
          aDomain({
            name: "shop.example.com",
            certificate: issued,
            routes: [
              { id: "rte_shop-example-com", name: "shop-example-com", service: "web", port: 80 },
              { id: "rte_shop-admin", name: "shop-admin", path: "/admin", service: "web", port: 80 },
            ],
            servers: [
              { serverId: SERVER, serverName: "hz-1" },
              { serverId: "srv_2", serverName: "hz-2" },
            ],
          }),
        ],
        "198.51.100.23",
        edits,
      ),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make shop.example.com private" });
    expect(sheet).toHaveTextContent("Its routes run on more than one server");
    expect(within(sheet).getByRole("button", { name: /Review plan/ })).toBeDisabled();
    await user.click(within(sheet).getByRole("button", { name: "Move the whole domain to hz-2" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits.map((e) => [e.resource?.name, e.servers])).toEqual([
      ["shop-example-com", ["srv_2"]],
      ["shop-admin", ["srv_2"]],
    ]);
    expect(edits[1]?.spec?.kind.value).toMatchObject({ domain: "shop.example.com", path: "/admin" });
  });

  it("says a private path shares its origin with the rest of its host, and the whole domain doesn't (#598's review, M4)", async () => {
    const domain = () =>
      aDomain({
        name: "shop.example.com",
        certificate: issued,
        routes: [
          { id: "rte_shop-example-com", name: "shop-example-com", service: "web", port: 80 },
          { id: "rte_shop-admin", name: "shop-admin", path: "/admin", service: "web", port: 80 },
        ],
      });
    const shared = "Other paths of shop.example.com share its origin and can reach it";
    const { unmount } = renderAt("/domains?private=rte_shop-admin", privateApi([domain()], "198.51.100.23", []));
    const path = await screen.findByRole("dialog", { name: /private/ });
    expect(within(path).getByRole("region", { name: "What a stranger gets" })).toHaveTextContent(shared);
    unmount();
    renderAt("/domains?private=rte_shop-example-com", privateApi([domain()], "198.51.100.23", []));
    const whole = await screen.findByRole("dialog", { name: "Make shop.example.com private" });
    expect(whole).not.toHaveTextContent(shared);
  });

  it("offers the providers the route's project may use, once it knows which project that is (ADR 0087)", async () => {
    const user = userEvent.setup();
    const asked: string[] = [];
    const domains = [aDomain({ name: "app.example.com", certificate: issued, route: { trustedProxies: [] } })];
    renderAt(
      "/domains?private=rte_app-example-com",
      api(domains, {
        more: {
          auth: { listSessions: () => ({ sessions: [{ id: "ses_1", address: "198.51.100.23", current: true }] }) },
          domains: {
            listDomains: () => ({ domains }),
            listSigninProviders: (req: { project: string }) => {
              asked.push(req.project);
              return { providers: req.project === "prj_1" ? [{ name: "shop-auth", displayName: "Shop's" }] : [] };
            },
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make app.example.com private" });
    await user.click(within(sheet).getByRole("checkbox", { name: "Sign in with a provider" }));
    await waitFor(() => expect(within(sheet).getByRole("combobox", { name: "Sign in with" })).toHaveValue("shop-auth"));
    expect(asked).toEqual(["prj_1"]);
  });

  it("shows the provider a route signs in with, where its project may no longer use it (ADR 0087)", async () => {
    const signIn = { provider: "old-auth", emails: ["mira@acme.dev"], generation: 1n };
    const domains = [
      aDomain({
        name: "shop.example.com",
        certificate: issued,
        routes: [{ id: "rte_shop-example-com", name: "shop-example-com", service: "web", port: 80, signIn }],
      }),
    ];
    renderAt(
      "/domains?private=rte_shop-example-com",
      api(domains, {
        more: {
          auth: { listSessions: () => ({ sessions: [{ id: "ses_1", address: "198.51.100.23", current: true }] }) },
          domains: {
            listDomains: () => ({ domains }),
            listSigninProviders: () => ({ providers: [{ name: "shop-auth", displayName: "Shop's" }] }),
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Who gets in to shop.example.com" });
    const picker = await within(sheet).findByRole("combobox", { name: "Sign in with" });
    await waitFor(() =>
      expect(
        within(picker).getByRole("option", { name: "old-auth, not available to this project" }),
      ).toBeInTheDocument(),
    );
    expect(picker).toHaveValue("old-auth");
    expect(within(sheet).getByText("Add it to the provider's sign-in and sign-out redirect addresses.")).toBeVisible();
  });

  it("offers anyone at your domain only where that isn't anyone at all (#598's final check, L3)", async () => {
    const user = userEvent.setup();
    const domains = [aDomain({ name: "app.example.com", certificate: issued, route: { trustedProxies: [] } })];
    renderAt(
      "/domains?private=rte_app-example-com",
      api(domains, {
        more: {
          auth: { listSessions: () => ({ sessions: [{ id: "ses_1", address: "198.51.100.23", current: true }] }) },
          domains: {
            listDomains: () => ({ domains }),
            listSigninProviders: () => ({
              providers: [
                { name: "google", displayName: "Google", issuer: "https://accounts.google.com" },
                { name: "ours", displayName: "Our Authentik", issuer: "https://auth.example.com/" },
              ],
            }),
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make app.example.com private" });
    await user.click(within(sheet).getByRole("checkbox", { name: "Sign in with a provider" }));
    const provider = within(sheet).getByRole("combobox", { name: "Sign in with" });
    await waitFor(() => expect(provider).toHaveValue("google"));
    expect(within(sheet).queryByRole("button", { name: /^Add anyone at/ })).toBeNull();
    await user.selectOptions(provider, "ours");
    expect(within(sheet).getByRole("button", { name: "Add anyone at acme.dev" })).toBeEnabled();
  });

  it("signs a route in with a provider: your email first, your domain a click away, and the address to register (ADR 0087)", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const domains = [aDomain({ name: "app.example.com", certificate: issued, route: { trustedProxies: [] } })];
    renderAt(
      "/domains?private=rte_app-example-com",
      api(domains, {
        more: {
          auth: { listSessions: () => ({ sessions: [{ id: "ses_1", address: "198.51.100.23", current: true }] }) },
          domains: {
            listDomains: () => ({ domains }),
            listSigninProviders: () => ({ providers: [{ name: "ours", displayName: "Our Authentik" }] }),
          },
          changes: {
            watchChange: feed<WatchChangeResponse>().stream,
            discardChange: () => ({}),
            proposeChange: (req) => {
              edits.push(...req.edits);
              return { change: webPlanned() };
            },
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make app.example.com private" });
    await user.click(within(sheet).getByRole("checkbox", { name: "Only these addresses" }));
    await user.click(within(sheet).getByRole("checkbox", { name: "Sign in with a provider" }));
    const who = within(sheet).getByRole("list", { name: "Who may sign in" });
    expect(who).toHaveTextContent("mira@acme.devyou");
    await waitFor(() => expect(within(sheet).getByRole("combobox", { name: "Sign in with" })).toHaveValue("ours"));
    expect(sheet).toHaveTextContent("https://app.example.com/.dockwell/signin/callback");
    expect(within(sheet).getByRole("button", { name: "Copy the redirect address" })).toBeEnabled();
    expect(sheet).toHaveTextContent("Once applied, a stranger is sent to sign in");
    await user.click(within(sheet).getByRole("button", { name: "Add anyone at acme.dev" }));
    const field = within(sheet).getByLabelText("Add an email, a domain or a group");
    await user.type(field, "ops{Enter}");
    // An address in letters outside ASCII is spelled more than one way, so it isn't taken.
    await user.type(field, "eve@b\u00fccher.example{Enter}");
    expect(sheet).toHaveTextContent("Write an email, a domain or a group, in ASCII");
    await user.clear(field);
    expect(who).toHaveTextContent("acme.devanyone at");
    expect(who).toHaveTextContent("opsgroup");
    await expectAccessible(document.body);
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({
      access: {
        allow: [],
        users: [],
        signIn: { provider: "ours", emails: ["mira@acme.dev"], emailDomains: ["acme.dev"], groups: ["ops"] },
      },
    });
  });

  it("through loopback, takes off the password it would make once you sign in with a provider (ADR 0087)", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const domains = [aDomain({ name: "app.example.com", certificate: issued, route: { trustedProxies: [] } })];
    renderAt(
      "/domains?private=rte_app-example-com",
      api(domains, {
        more: {
          auth: { listSessions: () => ({ sessions: [{ id: "ses_1", address: "127.0.0.1", current: true }] }) },
          domains: {
            listDomains: () => ({ domains }),
            listSigninProviders: () => ({ providers: [{ name: "ours", displayName: "Our Authentik" }] }),
          },
          changes: {
            watchChange: feed<WatchChangeResponse>().stream,
            discardChange: () => ({}),
            proposeChange: (req) => {
              edits.push(...req.edits);
              return { change: webPlanned() };
            },
          },
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make app.example.com private" });
    const password = within(sheet).getByRole("checkbox", { name: "Ask for a password" });
    await waitFor(() => expect(password).toBeChecked());
    await user.click(within(sheet).getByRole("checkbox", { name: "Sign in with a provider" }));
    expect(password).not.toBeChecked();
    await waitFor(() => expect(within(sheet).getByRole("button", { name: /Review plan/ })).toBeEnabled());
    await user.click(within(sheet).getByRole("button", { name: /Review plan/ }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({
      access: { users: [], signIn: { provider: "ours", emails: ["mira@acme.dev"] } },
    });
  });

  it("says a stranger is sent to sign in, and keeps how a route signs in as its domain moves (ADR 0087)", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    const signIn = { provider: "ours", emails: ["mira@acme.dev"], sessionHours: 12, generation: 2n };
    renderAt(
      "/domains?private=rte_shop-example-com",
      privateApi(
        [
          aDomain({
            name: "shop.example.com",
            certificate: issued,
            routes: [{ id: "rte_shop-example-com", name: "shop-example-com", service: "web", port: 80, signIn }],
            servers: [
              {
                serverId: SERVER,
                serverName: "hz-1",
                status: {
                  domain: "shop.example.com",
                  certificate: issued,
                  strangers: [{ path: "", outcome: StrangerOutcome.SENT_TO_SIGN_IN, said: "auth.example.com" }],
                },
              },
              { serverId: "srv_2", serverName: "hz-2" },
            ],
          }),
        ],
        "198.51.100.23",
        edits,
      ),
    );
    const sheet = await screen.findByRole("dialog", { name: "Who gets in to shop.example.com" });
    expect(within(sheet).getByRole("region", { name: "What a stranger gets" })).toHaveTextContent(
      "On hz-1, a stranger is sent to sign in at auth.example.com",
    );
    expect(within(sheet).getByRole("checkbox", { name: "Sign in with a provider" })).toBeChecked();
    await user.click(within(sheet).getByRole("button", { name: "Move the whole domain to hz-2" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits[0]?.spec?.kind.value).toMatchObject({
      access: { signIn: { provider: "ours", emails: ["mira@acme.dev"], sessionHours: 12 } },
    });
  });

  it("asks for no password where a browser would send it over plain HTTP, and offers HTTPS", async () => {
    const user = userEvent.setup();
    const edits: ProposeChangeRequest["edits"] = [];
    renderAt(
      "/domains?private=rte_lan-example-com",
      privateApi(
        [
          aDomain({
            name: "lan.example.com",
            certificate: certificate(CertificateState.NONE),
            routes: [
              {
                id: "rte_lan-example-com",
                name: "lan-example-com",
                service: "web",
                port: 80,
                tls: "off",
                plainForAnyone: true,
              },
              {
                id: "rte_lan-api",
                name: "lan-api",
                path: "/api",
                service: "web",
                port: 8080,
                tls: "off",
                plainForAnyone: true,
              },
            ],
          }),
        ],
        "198.51.100.23",
        edits,
      ),
    );
    const sheet = await screen.findByRole("dialog", { name: "Make lan.example.com private" });
    const asks = within(sheet).getByRole("checkbox", { name: "Ask for a password" });
    expect(asks).toBeDisabled();
    expect(asks).not.toBeChecked();
    expect(sheet).toHaveTextContent(
      "Visitors reach it over plain HTTP, so a password would cross the network in the clear.",
    );
    // A list still works: the server sees each visitor as themselves.
    expect(within(sheet).getByRole("checkbox", { name: "Only these addresses" })).toBeChecked();
    await user.click(within(sheet).getByRole("button", { name: "Turn on HTTPS for this domain" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(edits.map((e) => e.resource?.name)).toEqual(["lan-example-com", "lan-api"]);
    for (const edit of edits) {
      expect(edit.spec?.kind.value).toMatchObject({ domain: "lan.example.com", tls: "", plainForAnyone: false });
    }
  });

  it("says plainly when a private route lets a stranger in", async () => {
    const strangers = [{ path: "", outcome: StrangerOutcome.LET_IN, status: 200, said: "200 OK" }];
    renderAt(
      "/domains",
      api([
        aDomain({
          name: "app.example.com",
          route: { allow: ["203.0.113.0/24"] },
          server: { status: { domain: "app.example.com", certificate: issued, strangers } },
        }),
      ]),
    );
    const row = await rowOf(/app\.example\.com/);
    const fact = row.querySelector(".private-fact");
    expect(fact).toHaveTextContent("Private · A stranger gets in");
    expect(fact).toHaveClass("is-warning");
  });
});

describe("Cloudflare on the list (#820)", () => {
  const provider = {
    id: "dnp_1",
    name: "cloudflare",
    provider: "cloudflare",
    zones: ["example.com"],
    managedRecords: 3,
    readAt: timestampFromDate(new Date(Date.now() - 3 * 60_000)),
  };
  const published = (name: string, state: PublishedState, way = RouteWay.SERVER_TUNNEL) => ({
    ...aDomain({ name, certificate: certificate(CertificateState.NONE), route: { tls: "off" } }),
    published: [{ name, way, tunnel: "web-1", state }],
  });
  const withCloudflare = (domains: ReturnType<typeof aDomain>[], more: Api["domains"] = {}) =>
    api(domains, {
      more: {
        domains: { listDomains: () => ({ domains }), listDnsProviders: () => ({ providers: [provider] }), ...more },
        changes: { watchChange: feed<WatchChangeResponse>().stream, proposeChange: () => ({ change: webPlanned() }) },
      },
    });
  /** A row's cell in the At Cloudflare column, the last but its menu's. */
  const atCloudflare = async (name: RegExp) => {
    await screen.findByRole("columnheader", { name: "At Cloudflare" }, { timeout: 5000 });
    return within(await rowOf(name))
      .getAllByRole("cell")
      .at(-2) as HTMLElement;
  };

  it.each([
    [
      "published through the zone's rule",
      PublishedState.PUBLISHED,
      RouteWay.SERVER_TUNNEL,
      "Publishedby *.example.com",
      "",
    ],
    ["published proxied", PublishedState.PUBLISHED, RouteWay.PROXY, "Publishedproxied", ""],
    [
      "gone from the tunnel",
      PublishedState.GONE_FROM_TUNNEL,
      RouteWay.SERVER_TUNNEL,
      "Not in the tunnel any more",
      "Put wiki.example.com back at Cloudflare",
    ],
    [
      "its record gone",
      PublishedState.RECORD_GONE,
      RouteWay.SERVER_TUNNEL,
      "Its DNS record is gone at Cloudflare",
      "Put wiki.example.com back at Cloudflare",
    ],
    [
      "made in Cloudflare",
      PublishedState.CAN_TAKE_ON,
      RouteWay.SERVER_TUNNEL,
      "Made in Cloudflare",
      "Manage in Dockwell",
    ],
    [
      "its rule at the app's port",
      PublishedState.CAN_MOVE,
      RouteWay.SERVER_TUNNEL,
      "points at the app's own port",
      "Move it to Dockwell",
    ],
    [
      "its tunnel elsewhere too",
      PublishedState.TUNNEL_SHARED,
      RouteWay.SERVER_TUNNEL,
      "runs on another server too",
      "",
    ],
    ["its tunnel unproven", PublishedState.TUNNEL_UNPROVEN, RouteWay.SERVER_TUNNEL, "can't prove its tunnel", ""],
    ["its tunnel deleted", PublishedState.TUNNEL_DELETED, RouteWay.SERVER_TUNNEL, "was deleted in Cloudflare", ""],
  ])("says a name %s, with its action", async (_, state, way, words, action) => {
    renderAt("/domains", withCloudflare([published("wiki.example.com", state, way)]));
    const cell = await atCloudflare(/^wiki\.example\.com/);
    await waitFor(() => expect(cell).toHaveTextContent(words), { timeout: 5000 });
    const buttons = within(cell).queryAllByRole("button");
    if (action) expect(buttons.map((b) => b.getAttribute("aria-label") ?? b.textContent)).toEqual([action]);
    else expect(buttons).toEqual([]);
  });

  it("shows nothing there for a name published by hand", async () => {
    renderAt(
      "/domains",
      withCloudflare([
        published("wiki.example.com", PublishedState.PUBLISHED),
        aDomain({ name: "hand.example.com", certificate: issued }),
      ]),
    );
    await rowOf(/^wiki\.example\.com/);
    expect((await atCloudflare(/^hand\.example\.com/)).textContent).toBe("");
  });

  it("says in the Redirects column what a website's list sends to a domain", async () => {
    renderAt(
      "/domains",
      api([
        aDomain({ name: "shop.example.com", certificate: issued }),
        aDomain({
          name: "old.example.org",
          certificate: issued,
          route: {
            service: "",
            port: 0,
            redirect: { to: "https://shop.example.com", temporary: false, dropPath: false },
          },
        }),
      ]),
    );
    await screen.findByRole("columnheader", { name: "Redirects" });
    expect(await rowOf(/^shop\.example\.com/)).toHaveTextContent("from old.example.org");
  });

  it("puts each Cloudflare connection beside the list, and Sync now reads it once, with the token's rights", async () => {
    const user = userEvent.setup();
    const synced: string[] = [];
    renderAt(
      "/domains",
      withCloudflare([published("wiki.example.com", PublishedState.PUBLISHED)], {
        syncDnsProvider: (req) => {
          synced.push(req.id);
          return { provider: { ...provider, managedRecords: 4, readAt: timestampFromDate(new Date()) } };
        },
        checkDnsProvider: () => ({
          capabilities: [
            { capability: Capability.DNS, state: CapabilityState.HAS },
            { capability: Capability.TUNNELS, state: CapabilityState.HAS },
          ],
        }),
      }),
    );
    const panel = await screen.findByRole("region", { name: "Cloudflare" }, { timeout: 5000 });
    await waitFor(() => expect(panel).toHaveTextContent("3 managed by Dockwell"), { timeout: 5000 });
    expect(panel).toHaveTextContent("Edits DNS in its zone");
    // Read three minutes before the file loaded, which may be longer ago by now.
    expect(panel).toHaveTextContent(/Last sync\d+ min ago/);
    await user.click(await within(panel).findByRole("button", { name: "Sync now" }));
    await waitFor(() => expect(panel).toHaveTextContent("4 managed by Dockwell"), { timeout: 5000 });
    expect(synced).toEqual(["dnp_1"]);
    expect(panel).toHaveTextContent("Edits DNS, publishes through tunnels");
    expect(within(panel).getByRole("button", { name: "Replace token" })).toBeVisible();
  });

  it("offers Add it to this token on the Cloudflare panel when Sync now sees missing tunnel rights", async () => {
    const user = userEvent.setup();
    const fixUrl = "https://dash.cloudflare.com/acc-1/api-tokens";
    renderAt(
      "/domains",
      withCloudflare([published("wiki.example.com", PublishedState.PUBLISHED)], {
        syncDnsProvider: () => ({
          provider: { ...provider, managedRecords: 3, readAt: timestampFromDate(new Date()) },
        }),
        checkDnsProvider: () => ({
          makesTokens: true,
          capabilities: [
            { capability: Capability.DNS, state: CapabilityState.HAS },
            { capability: Capability.TUNNELS, state: CapabilityState.LACKS, fixUrl },
          ],
        }),
      }),
    );
    const panel = await screen.findByRole("region", { name: "Cloudflare" }, { timeout: 5000 });
    await user.click(await within(panel).findByRole("button", { name: "Sync now" }));
    await waitFor(() => expect(panel).toHaveTextContent("Edits DNS, lacks Cloudflare Tunnel edit"), { timeout: 5000 });
    expect(within(panel).getByRole("link", { name: "Add it to this token" })).toHaveAttribute("href", fixUrl);
    expect(panel).toHaveTextContent("This token can make other tokens");
    expect(within(panel).getByRole("link", { name: "Make a narrower one" })).toHaveAttribute("href", fixUrl);
  });

  it("shows separate API token and Tunnels token rows with their own links when a second token is set", async () => {
    const user = userEvent.setup();
    const mainUrl = "https://dash.cloudflare.com/acc-1/api-tokens";
    const tunnelUrl = "https://dash.cloudflare.com/profile/api-tokens";
    const splitProvider = { ...provider, tunnelApiTokenSet: true };
    renderAt(
      "/domains",
      withCloudflare([published("wiki.example.com", PublishedState.PUBLISHED)], {
        listDnsProviders: () => ({ providers: [splitProvider] }),
        syncDnsProvider: () => ({
          provider: { ...splitProvider, managedRecords: 3, readAt: timestampFromDate(new Date()) },
        }),
        checkDnsProvider: () => ({
          makesTokens: true,
          mainTokenMakesTokens: false,
          tunnelTokenMakesTokens: true,
          tokenUrl: mainUrl,
          tunnelTokenUrl: tunnelUrl,
          tunnelTokenVerified: true,
          capabilities: [
            { capability: Capability.DNS, state: CapabilityState.HAS },
            { capability: Capability.OWN_RIGHTS, state: CapabilityState.LACKS, fixUrl: mainUrl },
            { capability: Capability.TUNNELS, state: CapabilityState.LACKS, fixUrl: tunnelUrl },
          ],
        }),
      }),
    );
    const panel = await screen.findByRole("region", { name: "Cloudflare" }, { timeout: 5000 });
    expect(panel).toHaveTextContent("Tunnels token");
    expect(panel).toHaveTextContent("Used for tunnels");
    await user.click(await within(panel).findByRole("button", { name: "Sync now" }));
    await waitFor(() => expect(panel).toHaveTextContent("Lacks Cloudflare Tunnel edit"), { timeout: 5000 });
    const fixLinks = within(panel).getAllByRole("link", { name: "Add it to this token" });
    expect(fixLinks).toHaveLength(2);
    expect(fixLinks[0]).toHaveAttribute("href", mainUrl);
    expect(fixLinks[1]).toHaveAttribute("href", tunnelUrl);
    expect(panel).toHaveTextContent("The tunnels' token can make other tokens");
    expect(within(panel).getByRole("link", { name: "Make a narrower one" })).toHaveAttribute("href", tunnelUrl);
  });

  it("says why Sync now didn't read, and when to try again", async () => {
    const user = userEvent.setup();
    renderAt(
      "/domains",
      withCloudflare([published("wiki.example.com", PublishedState.PUBLISHED)], {
        syncDnsProvider: () => {
          throw new ConnectError(
            "Cloudflare said too many requests, so Dockwell waits before it reads again. Sync again in 42s",
            Code.ResourceExhausted,
          );
        },
        checkDnsProvider: () => ({}),
      }),
    );
    const panel = await screen.findByRole("region", { name: "Cloudflare" }, { timeout: 5000 });
    await user.click(await within(panel).findByRole("button", { name: "Sync now" }));
    await waitFor(() => expect(panel).toHaveTextContent("Sync again in 42s"), { timeout: 5000 });
  });

  it("shows below an admin a connection's name and zone, and nothing to sync", async () => {
    renderAt("/domains", {
      ...withCloudflare([published("wiki.example.com", PublishedState.PUBLISHED)], {
        listDnsProviders: () => ({ providers: [{ id: "dnp_1", name: "cloudflare", zones: ["example.com"] }] }),
      }),
      auth: { getAuthState: () => authState({ user: { ...mira, role: Role.DEVELOPER } }) },
    });
    const panel = await screen.findByRole("region", { name: "Cloudflare" }, { timeout: 5000 });
    expect(panel).toHaveTextContent("example.com");
    expect(panel).not.toHaveTextContent("managed by Dockwell");
    expect(within(panel).queryByRole("button", { name: "Sync now" })).toBeNull();
  });

  it("shows a count subtitle and rests the empty state inside a panel when there are no domains (#1073, G5)", async () => {
    const { container } = renderAt("/domains", api([]));
    expect(await screen.findByRole("heading", { name: "No domains yet" })).toBeVisible();
    expect(container.querySelector(".page-lead")).toHaveTextContent("0 domains");
    expect(container.querySelector(".dw-empty-state")).not.toBeNull();
  });
});
