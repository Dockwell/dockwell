// SPDX-License-Identifier: AGPL-3.0-only

// Trace a request, computed (ADR 0144). The fake Docker Engine runs neither ingress
// nor a private network, so, as in fleet-owner-dns, the fleet's reads and the trace
// are answered by hand: a fleet domain on web-1 and web-2, traced first with
// nothing failing, then with web-2 not serving it, and once capped. The real control
// plane is asked too, for a host it doesn't serve, which it refuses before reading
// anything. Desktop and phone.
import type { Route } from "playwright-core";
import type { Flow } from "./flows.ts";
import { atWidth, onTop } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

const domain = "shop.trace.test";
const servers = ["web-1", "web-2"];
const message = (...fields: Buffer[]) => Buffer.concat(fields);
const frame = (b: Buffer, flag = 0) => {
  const head = Buffer.alloc(5);
  head[0] = flag;
  head.writeUInt32BE(b.length, 1);
  return message(head, b);
};
const answer = (route: Route, body: Buffer) => route.fulfill({ contentType: "application/proto", body });
const identity = (name: string) => message(bytes(1, `srv_${name}`), bytes(2, name));

// TraceState, TraceStepKind and the rest, by number, as domain.proto has them.
const OK = 1,
  PROBLEM = 2;
const DNS = 1,
  INGRESS = 2,
  CERTIFICATE = 3,
  ROUTE = 4,
  REPLICA = 5;
const NOT_SERVING = 5,
  TRAFFIC_NOT_SERVING = 3;

/** One ingress server's steps: serving or not, its certificate, and both replicas. */
function ingress(name: string, ip: string, serving: boolean): Buffer {
  const step = (...fields: Buffer[]) => bytes(5, message(...fields));
  return bytes(
    3,
    message(
      identity(name),
      bytes(3, "fra"),
      bytes(4, ip),
      serving
        ? step(number(1, INGRESS), number(2, OK))
        : step(number(1, INGRESS), number(2, PROBLEM), number(3, NOT_SERVING), number(5, TRAFFIC_NOT_SERVING)),
      step(
        number(1, CERTIFICATE),
        number(2, OK),
        bytes(
          7,
          message(
            number(1, 1),
            bytes(3, domain),
            bytes(4, number(1, 1_800_000_000)),
            number(5, 1),
            number(6, 1),
            number(7, 1),
          ),
        ),
      ),
      step(
        number(1, REPLICA),
        number(2, OK),
        bytes(
          9,
          message(
            bytes(1, "shop"),
            bytes(2, "srv_web-1"),
            bytes(3, "web-1"),
            number(5, 1),
            number(6, 2),
            number(7, name === "web-1" ? 1 : 0),
            bytes(8, name === "web-1" ? "" : "public_ipv4"),
          ),
        ),
        bytes(
          9,
          message(
            bytes(1, "shop"),
            bytes(2, "srv_web-2"),
            bytes(3, "web-2"),
            number(5, 1),
            number(6, 1),
            number(7, name === "web-2" ? 1 : 0),
            bytes(8, name === "web-2" ? "" : "public_ipv4"),
          ),
        ),
        number(10, 1),
      ),
      number(7, serving ? OK : PROBLEM),
    ),
  );
}

/** A trace of shop.trace.test/cart: web-2 serving or not, and capped or not. */
function trace(web2: boolean, capped: boolean): Buffer {
  const now = Math.floor(Date.now() / 1000);
  const result = web2
    ? message(number(1, OK), number(5, 2), number(8, 2), number(9, 2))
    : message(
        number(1, PROBLEM),
        number(2, INGRESS),
        number(3, NOT_SERVING),
        number(4, 1),
        number(5, 2),
        bytes(6, "srv_web-2"),
        bytes(7, "web-2"),
      );
  return bytes(
    1,
    message(
      bytes(1, result),
      bytes(
        2,
        message(
          number(1, DNS),
          number(2, OK),
          bytes(4, message(bytes(1, "192.0.2.10"), bytes(2, "srv_web-1"), bytes(3, "web-1"))),
          bytes(4, message(bytes(1, "192.0.2.11"), bytes(2, "srv_web-2"), bytes(3, "web-2"))),
        ),
      ),
      bytes(
        2,
        message(
          number(1, ROUTE),
          number(2, OK),
          bytes(8, message(bytes(2, "shop"), bytes(4, "production"), bytes(5, "shop"))),
        ),
      ),
      ...(web2 ? [] : [ingress("web-2", "192.0.2.11", false)]),
      ingress("web-1", "192.0.2.10", true),
      ...(web2 ? [ingress("web-2", "192.0.2.11", true)] : []),
      bytes(4, number(1, 1)),
      bytes(4, number(1, 2)),
      ...(capped ? [bytes(5, number(1, now + 40)), number(11, 1)] : []),
      bytes(6, number(1, now - 20)),
      bytes(7, domain),
      bytes(8, "/cart"),
      // TRACE_DNS_MODE_KEPT: a connected provider keeps the records.
      number(13, 1),
    ),
  );
}

/** A trace of old.trace.test/x, whose route redirects to shop.trace.test/sale, followed one hop. */
function redirected(): Buffer {
  const now = Math.floor(Date.now() / 1000);
  return bytes(
    1,
    message(
      bytes(1, message(number(1, OK), number(5, 1), number(8, 1))),
      bytes(
        2,
        message(
          number(1, DNS),
          number(2, OK),
          bytes(4, message(bytes(1, "192.0.2.10"), bytes(2, "srv_web-1"), bytes(3, "web-1"))),
        ),
      ),
      bytes(
        2,
        message(number(1, ROUTE), number(2, OK), bytes(8, message(bytes(6, `https://${domain}/sale`), number(7, 301)))),
      ),
      bytes(
        3,
        message(
          identity("web-1"),
          bytes(4, "192.0.2.10"),
          bytes(5, message(number(1, INGRESS), number(2, OK))),
          bytes(5, message(number(1, CERTIFICATE), number(2, OK), bytes(7, message(number(1, 4))))),
          number(7, OK),
        ),
      ),
      bytes(6, number(1, now)),
      bytes(7, "old.trace.test"),
      bytes(8, "/x"),
      bytes(
        10,
        message(
          bytes(1, `https://${domain}/sale`),
          bytes(2, domain),
          bytes(3, message(bytes(2, "shop"), bytes(4, "production"), bytes(5, "shop"))),
        ),
      ),
    ),
  );
}

export const flow: Flow = {
  order: 527,
  shard: 1,
  async run(page, { origin, step, shoot }) {
    // The real control plane refuses a host it doesn't serve, before reading anything.
    step("Trace: a host Dockwell doesn't serve is refused");
    const refused = await page.request.get(`${origin}/v1/domains/trace`, {
      params: { url: "https://nowhere.example.net/" },
    });
    if (refused.status() !== 404 || !(await refused.text()).includes("Trace a domain from your Domains list"))
      throw new Error(`A host Dockwell doesn't serve: ${refused.status()} ${await refused.text()}`);

    const envs = (await (await page.request.get(`${origin}/v1/resources?kind=environment`)).json()) as {
      resources: { id: string }[];
    };
    const env = envs.resources[0]?.id;
    if (!env) throw new Error("No environment for the fleet");
    const watch = /ServerService\/WatchServers(\?|$)/;
    const domains = /DomainService\/ListDomains(\?|$)/;
    const traces = /DomainService\/TraceRequest(\?|$)/;
    const path = /DomainService\/GetTrafficPath(\?|$)/;
    let web2 = true;
    let capped = false;
    const asked: string[] = [];
    try {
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
      await page.route(domains, (route) =>
        answer(
          route,
          bytes(
            1,
            message(
              bytes(1, domain),
              bytes(2, env),
              bytes(3, `https://${domain}`),
              bytes(4, message(bytes(1, "rte_trace"), bytes(2, "shop"), bytes(4, "shop"), number(5, 80))),
              ...servers.map((name) => bytes(5, identity(name))),
              number(560, 1),
            ),
          ),
        ),
      );
      // Traffic path, as Domains opens it: both servers serving, a replica on each.
      await page.route(path, (route) => {
        const ti = (name: string) => bytes(3, message(identity(name), bytes(3, "fra"), number(4, 1)));
        const replica = (name: string) =>
          bytes(5, message(bytes(1, "shop"), bytes(2, `srv_${name}`), bytes(3, name), number(5, 4)));
        return answer(
          route,
          bytes(
            1,
            message(
              bytes(1, domain),
              ...servers.map(ti),
              bytes(4, message(bytes(2, "shop"), bytes(4, "production"), bytes(5, "shop"))),
              ...servers.map(replica),
              number(6, 1),
              number(8, 2),
              number(9, 30),
              bytes(651, env),
            ),
          ),
        );
      });
      await page.route(traces, (route) => {
        // The panel asks with GET where a call has no side effects, the message in the address.
        const request = route.request();
        const inAddress = new URL(request.url()).searchParams.get("message");
        asked.push(
          (request.postDataBuffer() ?? (inAddress ? Buffer.from(inAddress, "base64url") : Buffer.alloc(0))).toString(
            "latin1",
          ),
        );
        return answer(route, asked.at(-1)?.includes("old.trace.test") ? redirected() : trace(web2, capped));
      });

      for (const width of [1440, 390]) {
        step(`Trace: trace a URL from Domains at ${width} px`);
        web2 = true;
        capped = false;
        await atWidth(page, { width, height: width === 390 ? 844 : 900 });
        await page.goto(`${origin}/domains`);
        if (width === 390) {
          // A phone has no page actions: the domain's own menu offers it.
          await page
            .getByRole("button", { name: `Actions for ${domain}` })
            .first()
            .click();
          await page.getByRole("menuitem", { name: "Trace a request" }).click();
        } else {
          await page.getByRole("button", { name: "Trace a request" }).first().click();
        }
        const sheet = onTop(page.getByRole("dialog", { name: "Trace a request" }));
        const field = sheet.getByRole("textbox", { name: "URL to trace" });
        await field.fill(`https://${domain}/cart`);
        await sheet.getByRole("button", { name: "Trace", exact: true }).click();
        const line = sheet.getByRole("status");
        await line.getByText("Goes through 2 servers to 2 replicas").waitFor();
        if (!asked.at(-1)?.includes(`https://${domain}/cart`))
          throw new Error("The trace didn't ask for the URL typed");
        for (const words of [
          "192.0.2.10 (web-1) · 192.0.2.11 (web-2)",
          "To shop in shop / production",
          "One certificate for every server",
        ]) {
          await sheet.getByText(words, { exact: false }).first().waitFor();
        }
        await sheet
          .getByText(/Can't tell from here: which replica a request gets and what the app answers\./)
          .waitFor();
        if (await sheet.evaluate((el) => el.scrollWidth > el.clientWidth + 1))
          throw new Error(`The trace overflows at ${width} px`);
        await shoot(page, `fleet-trace-ok-${width}`);

        step(`Trace: a server that doesn't serve the domain leads at ${width} px`);
        web2 = false;
        await sheet.getByRole("button", { name: "Trace again" }).click();
        await line.getByText(`web-2 doesn't serve ${domain}.`).waitFor();
        await sheet.getByText("It doesn't answer for the domain with its certificate").waitFor();
        await sheet.getByRole("combobox", { name: "Ingress server" }).selectOption("srv_web-1");
        await sheet.getByText("It doesn't answer for the domain with its certificate").waitFor({ state: "hidden" });
        if (await sheet.evaluate((el) => el.scrollWidth > el.clientWidth + 1))
          throw new Error(`The failing trace overflows at ${width} px`);
        await shoot(page, `fleet-trace-problem-${width}`);

        step(`Trace: a capped trace says until when at ${width} px`);
        capped = true;
        await sheet.getByRole("button", { name: "Trace again" }).click();
        await sheet.getByText(/^This uses DNS as read at .+\. Trace again after .+\.$/).waitFor();

        step(`Trace: a redirect is followed to where it lands at ${width} px`);
        capped = false;
        await field.fill("https://old.trace.test/x");
        await sheet.getByRole("button", { name: "Trace again" }).click();
        await sheet.getByText(`Redirects to https://${domain}/sale with 301`).waitFor();
        await sheet.getByText(`https://${domain}/sale`, { exact: true }).waitFor();
        await sheet.getByText("to shop", { exact: false }).first().waitFor();
        if (await sheet.evaluate((el) => el.scrollWidth > el.clientWidth + 1))
          throw new Error(`The redirect trace overflows at ${width} px`);
        await shoot(page, `fleet-trace-redirect-${width}`);
        await page.keyboard.press("Escape");
        await sheet.waitFor({ state: "hidden" });

        step(`Trace: the trace under Traffic path at ${width} px`);
        capped = false;
        await page.goto(`${origin}/domains?traffic=${domain}`);
        const traffic = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        const here = traffic.getByRole("region", { name: "Trace a request" });
        await here.getByRole("textbox", { name: "URL to trace" }).fill(`https://${domain}/cart`);
        await here.getByRole("button", { name: "Trace", exact: true }).click();
        await here.getByRole("status").getByText(`web-2 doesn't serve ${domain}.`).waitFor();
        await here.scrollIntoViewIfNeeded();
        if (await traffic.evaluate((el) => el.scrollWidth > el.clientWidth + 1))
          throw new Error(`Traffic path with its trace overflows at ${width} px`);
        await shoot(page, `fleet-trace-in-path-${width}`, here);
        await page.keyboard.press("Escape");
      }
    } finally {
      for (const pattern of [watch, domains, traces, path]) await page.unroute(pattern);
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/domains`);
    }
  },
};
