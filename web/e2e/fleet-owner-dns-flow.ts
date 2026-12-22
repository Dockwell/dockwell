// SPDX-License-Identifier: AGPL-3.0-only

// Fake Docker runs neither a private network nor ingress. As in fleet-ingress,
// supply that fleet's reads and reviewed plans. Read public addresses back
// from the same delegation stand-in that the control plane uses.
import type { Route } from "playwright-core";
import type { Flow } from "./flows.ts";
import { atWidth, onTop } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

const domain = "shop.owner.test";
const ns = "ns.owner.test";
const ips = ["192.0.2.10", "192.0.2.11"];
const stale = "198.51.100.7";
const servers = ["web-1", "web-2", "web-3"];
const message = (...fields: Buffer[]) => Buffer.concat(fields);
const frame = (b: Buffer, flag = 0) => {
  const head = Buffer.alloc(5);
  head[0] = flag;
  head.writeUInt32BE(b.length, 1);
  return message(head, b);
};
const answer = (route: Route, body: Buffer) => route.fulfill({ contentType: "application/proto", body });

export const flow: Flow = {
  order: 526,
  shard: 1,
  async run(page, { origin, step, shoot, context }) {
    const base = process.env["DOCKWELL_TEST_DELEGATION"];
    if (!base) throw new Error("Missing delegation stand-in");
    const post = async (path: string, data: object) => {
      const res = await page.request.post(base + path, { data });
      if (!res.ok()) throw new Error(await res.text());
    };
    const steer = (addresses: string[]) =>
      post("/authoritative", { nameserver: ns, name: domain, type: "A", authoritative: true, addresses });
    await post("/delegation", { zone: "owner.test", state: "agreed", nameservers: [ns] });
    await steer([]);
    const envs = (await (await page.request.get(`${origin}/v1/resources?kind=environment`)).json()) as {
      resources: { id: string }[];
    };
    const env = envs.resources[0]?.id;
    if (!env) throw new Error("No environment for the fleet");
    const watch = /ServerService\/WatchServers(\?|$)/;
    const services = /ServiceService\/ListServices(\?|$)/;
    const domains = /DomainService\/ListDomains(\?|$)/;
    const paths = /DomainService\/(GetTrafficPath|ListTrafficPaths)(\?|$)/;
    const plan = /DomainService\/PlanFleetDomain(\?|$)/;
    const identity = (name: string) => message(bytes(1, `srv_${name}`), bytes(2, name));
    let waitKind: number = 0;
    let fleet = false,
      leaving = false,
      ever = false,
      // The fleet guard refuses web-2's automatic stop while no other server is
      // shown to serve the domain (ADR 0147).
      refused = false;
    await page.route(watch, (route) =>
      route.fulfill({
        contentType: "application/connect+proto",
        body: message(
          ...servers.map((name) => frame(bytes(1, message(identity(name), number(4, 1))))),
          frame(number(3, 1)),
          frame(Buffer.from("{}"), 2),
        ),
      }),
    );
    await page.route(services, (route) =>
      answer(
        route,
        bytes(
          1,
          message(
            bytes(1, "svc_owner"),
            bytes(2, message(bytes(1, "service"), bytes(2, env), bytes(3, "shop"))),
            bytes(5, bytes(1, bytes(1, "nginx"))),
          ),
        ),
      ),
    );
    await page.route(domains, (route) =>
      answer(
        route,
        bytes(
          1,
          message(
            bytes(1, domain),
            bytes(2, env),
            bytes(3, `https://${domain}`),
            bytes(4, message(bytes(1, "rte_owner"), bytes(2, "shop"), bytes(4, "shop"), number(5, 80))),
            ...servers.slice(0, fleet ? 3 : 1).map((name) => bytes(5, identity(name))),
            number(560, fleet ? 1 : 0),
          ),
        ),
      ),
    );
    await page.route(paths, async (route) => {
      const response = await page.request.get(`${base}/authoritative`, {
        params: { ns, name: domain, type: "A" },
      });
      const { addresses: seen = [] } = (await response.json()) as { addresses: string[] };
      ever ||= seen.length > 0;
      const state = seen.includes(stale) ? 4 : seen.length ? 6 : ever ? 2 : 3;
      const dns = message(
        number(1, state),
        ...ips
          .slice(0, leaving ? 1 : 2)
          .map((ip, i) =>
            bytes(2, message(bytes(1, "A"), bytes(2, ip), bytes(3, `srv_web-${i + 1}`), bytes(4, `web-${i + 1}`))),
          ),
        ...seen.map((ip) => bytes(3, ip)),
        bytes(4, number(1, Math.floor(Date.now() / 1000))),
        ...seen.filter((ip) => ip === stale).map((ip) => bytes(5, ip)),
        ...servers.map((name, i) =>
          bytes(
            7,
            message(
              identity(name),
              number(3, i === 2 ? 1 : 0),
              number(5, i === 1 && leaving ? 1 : 0),
              bytes(8, ips[i] ?? "192.0.2.12"),
            ),
          ),
        ),
      );
      await answer(
        route,
        bytes(
          1,
          message(
            bytes(1, domain),
            bytes(2, number(6, 60)),
            ...servers.map((name) => bytes(3, message(identity(name), number(4, 1)))),
            bytes(4, message(bytes(2, "shop"), bytes(3, "svc_owner"))),
            number(6, 1),
            ...(refused
              ? [
                  bytes(825, `Stop serving ${domain} on servers that left DNS`),
                  bytes(826, `No other server is shown to serve ${domain} over IPv4.`),
                  bytes(827, "srv_web-2"),
                ]
              : []),
            bytes(781, dns),
            bytes(
              661,
              message(
                number(780, 2),
                ...(waitKind
                  ? [
                      bytes(
                        781,
                        message(
                          number(1, waitKind),
                          bytes(2, "web-1"),
                          bytes(3, waitKind === 1 ? stale : "192.0.2.10"),
                        ),
                      ),
                    ]
                  : []),
                ...(waitKind === 3 ? [bytes(782, "192.0.2.11")] : []),
              ),
            ),
          ),
        ),
      );
    });
    await page.route(plan, (route) => {
      const body = route.request().postDataBuffer() ?? Buffer.alloc(0);
      const send = body.includes(bytes(782, "srv_web-3"));
      const summary = send ? `Send web-3 the certificate for ${domain}` : `Serve ${domain} from every server`;
      const change = message(
        bytes(1, "chg_owner"),
        bytes(2, summary),
        number(3, 1),
        bytes(
          7,
          message(
            bytes(1, "fp-owner"),
            bytes(2, number(2, 1)),
            bytes(
              3,
              message(
                bytes(1, "rte_owner"),
                bytes(2, message(bytes(1, "route"), bytes(2, env), bytes(3, "shop"))),
                number(3, 3),
              ),
            ),
          ),
        ),
      );
      return answer(route, bytes(1, change));
    });
    try {
      step("Owner DNS: plan every server without a connected zone");
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/domains`);
      const row = page.getByRole("row", { name: /shop\.owner\.test/ });
      await row.getByRole("button", { name: `Actions for ${domain}` }).click();
      const planned = page.waitForRequest(plan);
      await page.getByRole("menuitem", { name: "Serve from every server" }).click();
      const req = (await planned).postDataBuffer();
      if (!req?.includes(number(2, 1)) || !req.includes(bytes(1, domain))) throw new Error("Wrong fleet plan");
      fleet = true;
      await context.grantPermissions(["clipboard-read", "clipboard-write"], { origin });
      for (const width of [1440, 390]) {
        step(`Owner DNS: check readings, copy records and review delivery at ${width} px`);
        ever = leaving = refused = false;
        waitKind = 0;
        await steer([]);
        await atWidth(page, { width, height: width === 390 ? 844 : 900 });
        await page.goto(`${origin}/domains?traffic=${domain}`);
        const sheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        const dns = sheet.locator(".owner-dns");
        await dns.getByText("Not yet seen", { exact: true }).waitFor();
        const copy = async (label: string, expected: string) => {
          await dns.getByRole("button", { name: label, exact: true }).click();
          const text = await page.evaluate(() => navigator.clipboard.readText());
          if (text !== expected) throw new Error(`Wrong copied records: ${text}`);
        };
        await copy("Copy records", ips.map((ip) => `${domain}. 60 IN A ${ip}`).join("\n"));
        await copy("Copy 192.0.2.10", "192.0.2.10");
        for (const [state, addresses, kind] of [
          ["Matches", ips, 2],
          ["Matches", ips, 3],
          ["Stale", [...ips, stale], 1],
          ["Gone", [], 0],
        ] as const) {
          waitKind = kind;
          leaving = state === "Gone";
          await steer([...addresses]);
          await dns.getByRole("button", { name: "Check again" }).click();
          await dns.getByText(state, { exact: true }).waitFor();
          if (kind === 1) {
            await dns.getByText(/DNS still points at 198/).waitFor();
            await dns.getByText(/which isn't one of your servers/).waitFor();
          }
          if (kind === 2) await dns.getByText(/web-1 can't be reached/).waitFor();
          if (kind === 3) {
            await dns.getByText(/web-1 doesn't answer the certificate check at 192/).waitFor();
            await dns.getByText(/check what answers on port 80 on web-1/).waitFor();
            await dns.getByText(/Dockwell can't check shop.owner.test at 192/).waitFor();
            await shoot(page, `fleet-owner-dns-wait-${width}`);
          }
        }
        step(`Owner DNS: web-2's stop waits for a proven server at ${width} px`);
        refused = true;
        await dns.getByRole("button", { name: "Check again" }).click();
        await dns.getByText(`web-2 waits until another server is shown to serve ${domain}`).waitFor();
        await dns.getByRole("button", { name: "Stop serving anyway" }).waitFor();
        await shoot(page, `fleet-owner-dns-stop-waits-${width}`);
        refused = false;
        await dns.getByRole("button", { name: "Check again" }).click();
        await dns.getByRole("button", { name: "Stop serving now" }).waitFor();
        await copy("Copy records", `${domain}. 60 IN A 192.0.2.10`);
        if (
          await sheet.evaluate(
            (el) => el.scrollWidth > el.clientWidth + 1 || !!el.querySelector(".owner-dns")?.matches(":empty"),
          )
        )
          throw new Error("Traffic path overflows");
        await shoot(page, `fleet-owner-dns-path-${width}`);
        const send = page.waitForRequest(plan);
        await dns.getByRole("button", { name: "Send web-3 the certificate" }).click();
        if (!(await send).postDataBuffer()?.includes(bytes(782, "srv_web-3")))
          throw new Error("Wrong certificate destination");
      }
    } finally {
      for (const pattern of [watch, services, domains, paths, plan]) await page.unroute(pattern);
      await post("/reset", {});
      await context.clearPermissions();
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/domains`);
    }
  },
};
