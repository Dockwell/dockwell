// SPDX-License-Identifier: AGPL-3.0-only

// The Ingress tab on Domains (ADR 0144). The fake Docker Engine runs neither ingress
// nor a private network, so, as in fleet-trace, the fleet's reads are answered by
// hand: four servers, web-1 leaving a domain whose records you keep with its stop
// time, web-2 down with Bring back, web-3 with an agent too old for fleet routes and
// Update agent, and web-4 serving, the only one counted as such. With one server
// there are no tabs. Desktop, a narrow window and phone.
import type { Route } from "playwright-core";
import type { Flow } from "./flows.ts";
import { atWidth } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

const message = (...fields: Buffer[]) => Buffer.concat(fields);
const frame = (b: Buffer, flag = 0) => {
  const head = Buffer.alloc(5);
  head[0] = flag;
  head.writeUInt32BE(b.length, 1);
  return message(head, b);
};
const answer = (route: Route, body: Buffer) => route.fulfill({ contentType: "application/proto", body });
const identity = (name: string) => message(bytes(1, `srv_${name}`), bytes(2, name));

// IngressState, IngressNeedKind and TrafficProblem, by number, as domain.proto has them.
const SERVING = 1,
  NOT_SERVING = 3,
  LEAVING = 4;
const BRING_BACK = 1,
  UPDATE_AGENT = 2;
const OFFLINE = 1,
  OLD_AGENT = 4;
const CONNECTED = 1,
  UNREACHABLE = 2;

/** One server's row: its identity, region, address, state, share and domains. */
function row(name: string, ip: string, state: number, fields: Buffer[]): Buffer {
  return bytes(1, message(identity(name), bytes(3, "fra"), bytes(4, ip), number(5, state), ...fields));
}

function ingress(): Buffer {
  const stops = Math.floor(Date.now() / 1000) + 3600;
  return message(
    row("web-1", "192.0.2.10", LEAVING, [
      // A share of 0.75, as a double.
      Buffer.concat([
        Buffer.from([(8 << 3) | 1]),
        (() => {
          const b = Buffer.alloc(8);
          b.writeDoubleLE(0.75);
          return b;
        })(),
      ]),
      bytes(9, message(bytes(1, "own.example.org"), number(2, 1), number(4, 1))),
      number(12, 1),
      bytes(13, number(1, stops)),
    ]),
    row("web-2", "192.0.2.11", NOT_SERVING, [
      number(6, OFFLINE),
      bytes(9, message(bytes(1, "shop.example.com"), number(3, OFFLINE))),
      bytes(10, number(1, BRING_BACK)),
    ]),
    row("web-3", "192.0.2.12", NOT_SERVING, [
      number(6, OLD_AGENT),
      bytes(9, message(bytes(1, "shop.example.com"), number(3, OLD_AGENT))),
      bytes(10, number(1, UPDATE_AGENT)),
    ]),
    row("web-4", "192.0.2.13", SERVING, [bytes(9, message(bytes(1, "shop.example.com"), number(2, 1))), number(12, 1)]),
    // Summary: 1 of 4 serving, DNS you keep. Leaving isn't serving.
    bytes(2, message(number(1, 1), number(2, 4), number(4, 1))),
  );
}

export const flow: Flow = {
  order: 528,
  shard: 1,
  async run(page, { origin, step, shoot }) {
    const watch = /ServerService\/WatchServers(\?|$)/;
    const listIngress = /DomainService\/ListIngress(\?|$)/;
    let fleet: [string, number][] = [
      ["web-1", CONNECTED],
      ["web-2", UNREACHABLE],
      ["web-3", CONNECTED],
      ["web-4", CONNECTED],
    ];
    try {
      await page.route(watch, (route) =>
        route.fulfill({
          contentType: "application/connect+proto",
          body: message(
            ...fleet.map(([name, connection]) => frame(bytes(1, message(identity(name), number(4, connection))))),
            frame(number(3, 1)),
            frame(Buffer.from("{}"), 2),
          ),
        }),
      );
      await page.route(listIngress, (route) => answer(route, ingress()));

      for (const width of [1440, 800, 390]) {
        step(`Ingress: the tab beside Domains, with four servers, at ${width} px`);
        await atWidth(page, { width, height: width === 390 ? 844 : 900 });
        await page.goto(`${origin}/domains`);
        await page.getByRole("link", { name: /^Ingress/ }).click();
        await page.waitForURL(/\/domains\/ingress$/);
        const list = page.getByRole("list", { name: "Ingress servers" });
        await page.getByText("1 of 4 serving · DNS you keep").waitFor();
        const rowOf = (name: string) => list.locator(".ingress-row").filter({ hasText: name });
        await rowOf("web-1").getByText("Leaving").waitFor();
        await rowOf("web-1")
          .getByText(/^Stops at /)
          .waitFor();
        await rowOf("web-1").getByText("75% of connections").waitFor();
        await rowOf("web-2").getByText("Not serving").waitFor();
        await rowOf("web-2").getByRole("button", { name: "Copy the restart command" }).waitFor();
        await rowOf("web-3").getByRole("link", { name: "Upgrade agent" }).waitFor();
        await rowOf("web-4").getByText("Serving", { exact: true }).waitFor();
        // The action sits clear of the domains toggle at every width.
        const action = await rowOf("web-2").getByRole("button", { name: "Copy the restart command" }).boundingBox();
        const toggle = await rowOf("web-2").getByRole("button", { name: "1 domain" }).boundingBox();
        if (
          action &&
          toggle &&
          action.x < toggle.x + toggle.width &&
          toggle.x < action.x + action.width &&
          action.y < toggle.y + toggle.height &&
          toggle.y < action.y + action.height
        )
          throw new Error(`The restart command covers web-2's domains at ${width} px`);
        await rowOf("web-1").getByRole("button", { name: "1 domain" }).click();
        await rowOf("web-1").getByText("own.example.org").waitFor();
        if (await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth + 1))
          throw new Error(`The Ingress tab overflows at ${width} px`);
        await shoot(page, `fleet-ingress-tab-${width}`);
        await page
          .getByRole("link", { name: /^Domains/ })
          .first()
          .click();
        await page.waitForURL(/\/domains$/);
        await page.getByRole("link", { name: /^Ingress/ }).waitFor();
        await shoot(page, `fleet-ingress-tab-domains-${width}`);
      }

      step("Ingress: with one server there are no tabs");
      fleet = [["web-1", CONNECTED]];
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/domains`);
      await page.getByRole("heading", { name: "Domains", level: 1 }).waitFor();
      if ((await page.getByRole("link", { name: /^Ingress/ }).count()) > 0)
        throw new Error("Domains offers an Ingress tab with one server");
    } finally {
      for (const pattern of [watch, listIngress]) await page.unroute(pattern);
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/domains`);
    }
  },
};
