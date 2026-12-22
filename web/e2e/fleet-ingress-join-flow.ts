// SPDX-License-Identifier: AGPL-3.0-only

// A server that joins fleet ingress (ADR 0145). The fake Docker Engine runs neither
// ingress nor a private network, so, as in fleet-ingress-tab, the fleet's reads are
// answered by hand: web-1 to web-3 serving, and web-4, just joined, offered for
// three fleet domains. The Ingress tab shows it on its own row, outside the count;
// Add ingress server (desktop) and its row's Add (phone) plan it, each domain on its
// own line, one left out for a DNS move and one for a load balancer. A new server's
// last step in the add-server sheet offers the same. An install admin applies a
// join with the passkey its key asks for; a developer plans what sends no key alone,
// through the plan's switch; and a server waiting for a domain's key gets no records
// to copy, until an admin sends the certificate. Desktop, a narrow window and phone.
import type { Page, Route } from "playwright-core";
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

// IngressState, IngressNeedKind and Connection, by number, as the protos have them.
const SERVING = 1,
  NOT_SERVING = 3,
  NOT_INGRESS = 800;
const SEND_CERTIFICATE = 3;
const ADD = 800;
const CONNECTED = 1;
const PLANNED = 1,
  APPLIED = 3,
  JOINED = 2;
const UPDATE = 3;
const APPLY_ROOT_CHANGE = 8,
  DEVELOPER = 3;

/** A message without one field, every occurrence of it, the rest as it was. */
function without(buf: Buffer, field: number): Buffer {
  const kept: Buffer[] = [];
  let at = 0;
  const varint = () => {
    let n = 0;
    let shift = 1;
    for (;;) {
      const b = buf[at++] ?? 0;
      n += (b & 127) * shift;
      shift *= 128;
      if (b < 128) return n;
    }
  };
  while (at < buf.length) {
    const start = at;
    const tag = varint();
    const kind = tag & 7;
    if (kind === 2) {
      // The length is read first: at moves past it before the field is skipped.
      const len = varint();
      at += len;
    } else if (kind === 0) varint();
    else if (kind === 1) at += 8;
    else if (kind === 5) at += 4;
    if (Math.floor(tag / 8) !== field) kept.push(buf.subarray(start, at));
  }
  return Buffer.concat(kept);
}

/** The fields a request carries, by number: its length-delimited and varint ones. */
function fieldsOf(buf: Buffer): Map<number, Buffer> {
  const out = new Map<number, Buffer>();
  let at = 0;
  const varint = () => {
    let n = 0;
    let shift = 1;
    for (;;) {
      const b = buf[at++] ?? 0;
      n += (b & 127) * shift;
      shift *= 128;
      if (b < 128) return n;
    }
  };
  while (at < buf.length) {
    const tag = varint();
    const n = Math.floor(tag / 8);
    if ((tag & 7) === 2) {
      const len = varint();
      out.set(n, buf.subarray(at, at + len));
      at += len;
    } else {
      out.set(n, Buffer.from([varint()]));
    }
  }
  return out;
}

/** An ingress server serving one domain. */
function serving(name: string, ip: string): Buffer {
  return bytes(
    1,
    message(
      identity(name),
      bytes(3, "fra"),
      bytes(4, ip),
      number(5, SERVING),
      bytes(9, message(bytes(1, "shop.example.com"), number(2, 1))),
      number(12, 1),
    ),
  );
}

function ingress(): Buffer {
  return message(
    serving("web-1", "192.0.2.10"),
    serving("web-2", "192.0.2.11"),
    serving("web-3", "192.0.2.12"),
    // web-4: on none of them, offered for three.
    bytes(
      1,
      message(
        identity("web-4"),
        bytes(3, "fra"),
        bytes(4, "192.0.2.13"),
        number(5, NOT_INGRESS),
        bytes(10, number(1, ADD)),
        number(800, 3),
      ),
    ),
    // Summary: 3 of 3 serving, at Cloudflare.
    bytes(2, message(number(1, 3), number(2, 3), bytes(3, "cloudflare"))),
  );
}

function change(state: number, summary = "Add web-4 to 2 domains"): Buffer {
  return message(bytes(1, "chg_e2ejoin"), bytes(2, summary), number(3, state));
}

/** A developer's join with only what sends no key: api.example.com. */
function alone(): Buffer {
  return message(
    bytes(1, change(PLANNED, "Add web-4 to api.example.com")),
    bytes(2, message(bytes(1, "api.example.com"), bytes(2, "env_e2e"), number(3, 1))),
  );
}

/** A join to a domain whose records you keep: web-4 waits for its key, with no records to set. */
function waiting(): Buffer {
  const note = message(
    bytes(1, "owner_dns_waits_key"),
    bytes(
      2,
      "web-4 waits for own.example.org's certificate. Once an install admin sends it, Traffic path gives the record to add.",
    ),
    bytes(4, "own.example.org"),
    bytes(4, "web-4"),
  );
  // Its route, on web-4 too, which a join's plan always updates.
  const route = message(
    bytes(1, "rte_e2eown"),
    bytes(2, message(bytes(1, "route"), bytes(2, "env_e2e"), bytes(3, "r-own"))),
    number(3, UPDATE),
    bytes(6, "srv_web-1"),
    bytes(6, "srv_web-4"),
    bytes(7, "srv_web-1"),
  );
  return message(
    bytes(
      1,
      message(
        bytes(1, "chg_e2ejoin"),
        bytes(2, "Add web-4 to own.example.org"),
        number(3, PLANNED),
        bytes(7, message(bytes(2, number(2, 1)), bytes(3, route), bytes(8, note))),
      ),
    ),
    bytes(2, message(bytes(1, "own.example.org"), bytes(2, "env_e2e"), number(3, 1))),
  );
}

/**
 * web-4 on own.example.org, waiting for its certificate: not serving it, with no
 * records to copy, and Send certificate as its need for an install admin alone.
 */
function waitingIngress(admin: boolean): Buffer {
  return message(
    serving("web-1", "192.0.2.10"),
    serving("web-2", "192.0.2.11"),
    serving("web-3", "192.0.2.12"),
    bytes(
      1,
      message(
        identity("web-4"),
        bytes(3, "fra"),
        bytes(4, "192.0.2.13"),
        number(5, NOT_SERVING),
        bytes(9, message(bytes(1, "own.example.org"))),
        admin ? bytes(10, message(number(1, SEND_CERTIFICATE), bytes(2, "own.example.org"))) : Buffer.alloc(0),
      ),
    ),
    bytes(2, message(number(1, 3), number(2, 4), bytes(3, "cloudflare"))),
  );
}

/** The plan a join makes: two domains added, one with its key, two left out. */
function joined(): Buffer {
  const line = (domain: string, fields: Buffer[]) =>
    bytes(2, message(bytes(1, domain), bytes(2, "env_e2e"), ...fields));
  return message(
    bytes(1, change(PLANNED)),
    line("api.example.com", [number(3, 1)]),
    line("shop.example.com", [number(3, 1), number(4, 1)]),
    line("docs.example.com", [
      bytes(
        5,
        "docs.example.com is moving to another DNS provider, so web-4 isn't added to it. Add it once the move finishes.",
      ),
    ]),
    line("lb.example.com", [
      bytes(5, "lb.example.com is served through a Hetzner load balancer, so a server can't be added to it here."),
    ]),
  );
}

async function readPlan(page: Page): Promise<void> {
  const plan = page.getByRole("dialog").filter({ hasText: "Add web-4 to 2 domains" });
  await plan.getByText("shop.example.com · Added, with its certificate key").waitFor();
  await plan.getByText("api.example.com · Added", { exact: true }).waitFor();
  await plan.getByText(/^docs\.example\.com is moving to another DNS provider/).waitFor();
  await plan.getByText(/^lb\.example\.com is served through a Hetzner load balancer/).waitFor();
}

async function closePlan(page: Page): Promise<void> {
  await page.keyboard.press("Escape");
  await page.getByRole("dialog").filter({ hasText: "Add web-4 to 2 domains" }).waitFor({ state: "detached" });
}

export const flow: Flow = {
  order: 529,
  shard: 2,
  async run(page, { origin, step, shoot }) {
    const watch = /ServerService\/WatchServers(\?|$)/;
    const listIngress = /DomainService\/ListIngress(\?|$)/;
    const planJoin = /DomainService\/PlanIngressJoin(\?|$)/;
    const discard = /ChangeService\/DiscardChange(\?|$)/;
    const ticket = /ServerService\/GetJoinTicket(\?|$)/;
    const apply = /ChangeService\/ApplyChange(\?|$)/;
    const watchChange = /ChangeService\/WatchChange(\?|$)/;
    const authState = /AuthService\/GetAuthState(\?|$)/;
    const planFleet = /DomainService\/PlanFleetDomain(\?|$)/;
    let answerJoin: (narrowed: boolean) => Buffer = () => joined();
    const fleet = ["web-1", "web-2", "web-3", "web-4"];
    let plans = 0;
    try {
      await page.route(watch, (route) =>
        route.fulfill({
          contentType: "application/connect+proto",
          body: message(
            ...fleet.map((name) => frame(bytes(1, message(identity(name), number(4, CONNECTED))))),
            frame(number(3, 1)),
            frame(Buffer.from("{}"), 2),
          ),
        }),
      );
      let ingressAnswer = ingress;
      await page.route(listIngress, (route) => answer(route, ingressAnswer()));
      // The change the last join planned, which the sheet's watch says again.
      let planned = change(PLANNED);
      await page.route(planJoin, (route) => {
        plans++;
        const asked = fieldsOf(route.request().postDataBuffer() ?? Buffer.alloc(0));
        const body = answerJoin(asked.has(2));
        planned = fieldsOf(body).get(1) ?? planned;
        return answer(route, body);
      });
      // The plan is answered by hand, so it's let go of by hand too.
      await page.route(discard, (route) => answer(route, Buffer.alloc(0)));

      for (const width of [1440, 800, 390]) {
        step(`Joins: web-4 offered on the Ingress tab, and planned, at ${width} px`);
        await atWidth(page, { width, height: width === 390 ? 844 : 900 });
        await page.goto(`${origin}/domains/ingress`);
        const list = page.getByRole("list", { name: "Ingress servers" });
        // Offered alone, it isn't one of the ingress servers.
        await page.getByText("3 of 3 serving · DNS at Cloudflare").waitFor();
        const row = list.locator(".ingress-row").filter({ hasText: "web-4" });
        await row.getByText("Not ingress").waitFor();
        await row.getByText("Can serve 3").waitFor();
        if (await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth + 1))
          throw new Error(`The Ingress tab overflows at ${width} px`);
        await shoot(page, `fleet-ingress-join-${width}`);
        const before = plans;
        if (width === 390) {
          await row.getByRole("button", { name: "Add to 3 domains" }).click();
        } else {
          await page.getByRole("button", { name: "Add ingress server" }).click();
          await page.getByRole("menuitem", { name: /web-4/ }).click();
        }
        await readPlan(page);
        if (plans !== before + 1) throw new Error(`Planning web-4's join asked ${plans - before} times`);
        await shoot(page, `fleet-ingress-join-plan-${width}`);
        await closePlan(page);
      }

      step("Joins: a server that just joined is offered in the add-server sheet");
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/servers`);
      await page.getByRole("button", { name: "Add server" }).first().click();
      const adding = page.getByRole("dialog", { name: "Add a server" });
      await adding.locator(".servers-add-command code").first().waitFor();
      // The ticket is real; that web-4 joined with it is said by hand.
      await page.route(ticket, (route) =>
        answer(
          route,
          bytes(1, message(bytes(1, "jtk_e2e"), number(2, JOINED), bytes(5, "srv_web-4"), bytes(6, "web-4"))),
        ),
      );
      await adding.getByText("web-4 can serve 3 domains").waitFor();
      await shoot(page, "fleet-ingress-join-add-server");
      await adding.getByRole("button", { name: "Add to 3 domains" }).click();
      await readPlan(page);
      await closePlan(page);

      step("Joins: an install admin applies a join with the passkey its key asks for");
      let applied = 0;
      let watched = PLANNED;
      // Whether applying asks for a passkey: a first key does, a developer's
      // owner-kept join doesn't.
      let passkeyFor = true;
      await page.route(apply, (route) => {
        const asked = fieldsOf(route.request().postDataBuffer() ?? Buffer.alloc(0));
        if ((asked.get(3)?.length ?? 0) > 0 || !passkeyFor) {
          applied++;
          watched = APPLIED;
          return answer(route, bytes(1, change(APPLIED)));
        }
        return route.fulfill({
          status: 403,
          contentType: "application/json",
          headers: { "Dockwell-Error": "needs_step_up" },
          json: {
            code: "permission_denied",
            message: "Confirm with a passkey",
            details: [
              {
                type: "dockwell.v1.StepUpNeeded",
                value: message(number(1, APPLY_ROOT_CHANGE), bytes(2, "chg_e2ejoin:")).toString("base64"),
              },
            ],
          },
        });
      });
      await page.route(watchChange, (route) =>
        route.fulfill({
          contentType: "application/connect+proto",
          // Planned until it's applied, as the sheet watches it from the start.
          body: message(frame(bytes(1, message(planned, number(3, watched)))), frame(Buffer.from("{}"), 2)),
        }),
      );
      await page.goto(`${origin}/domains/ingress`);
      await page.getByRole("button", { name: "Add ingress server" }).click();
      await page.getByRole("menuitem", { name: /web-4/ }).click();
      await readPlan(page);
      const passkey = page.waitForResponse((r) => /AuthService\/FinishStepUp/.test(r.url()) && r.ok());
      await page.getByRole("button", { name: /^Apply plan/ }).click();
      await passkey;
      await page.getByRole("button", { name: "Done", exact: true }).waitFor();
      if (applied !== 1) throw new Error(`The join applied ${applied} times`);
      await shoot(page, "fleet-ingress-join-applied");
      await page.getByRole("button", { name: "Done", exact: true }).click();
      watched = PLANNED;

      step("Joins: a developer adds web-4 alone to what sends no key, through the plan's switch");
      await page.route(authState, async (route) => {
        // Signed in as a developer on the whole install: the real answer, its grants
        // (10) replaced and the user's role (2.4) merged over it.
        const real = Buffer.from(await (await route.fetch()).body());
        return answer(
          route,
          message(without(real, 10), bytes(10, number(2, DEVELOPER)), bytes(2, number(4, DEVELOPER))),
        );
      });
      answerJoin = (narrowed) => (narrowed ? alone() : joined());
      await page.goto(`${origin}/domains/ingress`);
      await page
        .getByRole("list", { name: "Ingress servers" })
        .locator(".ingress-row")
        .filter({ hasText: "web-4" })
        .getByRole("button", { name: "Add to 3 domains" })
        .click();
      await readPlan(page);
      await page.getByText("An install admin applies this, as it sends web-4 certificate keys.").waitFor();
      const before = plans;
      await page.getByRole("switch", { name: "Add to the 1 other only" }).click();
      await page.getByRole("dialog").filter({ hasText: "Add web-4 to api.example.com" }).waitFor();
      if (plans !== before + 1) throw new Error(`The switch planned ${plans - before} times`);
      await shoot(page, "fleet-ingress-join-developer");
      await page.keyboard.press("Escape");
      await page.getByRole("dialog").filter({ hasText: "Add web-4 to api.example.com" }).waitFor({ state: "detached" });

      step("Joins: the developer adds web-4 to own.example.org, where it waits for its key with no records to copy");
      answerJoin = () => waiting();
      await page.goto(`${origin}/domains/ingress`);
      await page
        .getByRole("list", { name: "Ingress servers" })
        .locator(".ingress-row")
        .filter({ hasText: "web-4" })
        .getByRole("button", { name: "Add to 3 domains" })
        .click();
      const plan = page.getByRole("dialog").filter({ hasText: "Add web-4 to own.example.org" });
      await plan.getByText("web-4 waits for own.example.org's certificate.").waitFor();
      await plan.getByText("Once an install admin sends it, Traffic path gives the record to add.").waitFor();
      if ((await plan.getByRole("button", { name: /^Copy/ }).count()) > 0)
        throw new Error("A server waiting for its key was given records to copy");
      await shoot(page, "fleet-ingress-join-waiting");
      // It sends no key, so the developer applies it, with no passkey.
      passkeyFor = false;
      const appliedBefore = applied;
      await plan.getByRole("button", { name: /^Apply plan/ }).click();
      await page.getByRole("button", { name: "Done", exact: true }).waitFor();
      if (applied !== appliedBefore + 1) throw new Error("The developer's join didn't apply");
      await page.getByRole("button", { name: "Done", exact: true }).click();
      watched = PLANNED;
      passkeyFor = true;
      ingressAnswer = () => waitingIngress(false);
      await page.goto(`${origin}/domains/ingress`);
      const waits = page
        .getByRole("list", { name: "Ingress servers" })
        .locator(".ingress-row")
        .filter({ hasText: "web-4" });
      await waits.getByText("Not serving").waitFor();
      if ((await waits.getByRole("button", { name: /^(Copy records|Send web-4)/ }).count()) > 0)
        throw new Error(
          "A developer is offered records to copy, or the certificate to send, for a server waiting for its key",
        );
      await shoot(page, "fleet-ingress-join-waits-key");
      await page.unroute(authState);
      ingressAnswer = () => waitingIngress(true);

      step("Joins: an install admin sends web-4 own.example.org's certificate with a passkey");
      await page.route(planFleet, (route) => {
        const body = bytes(1, change(PLANNED, "Send web-4 the certificate for own.example.org"));
        planned = fieldsOf(body).get(1) ?? planned;
        return answer(route, body);
      });
      await page.goto(`${origin}/domains/ingress`);
      await page
        .getByRole("list", { name: "Ingress servers" })
        .locator(".ingress-row")
        .filter({ hasText: "web-4" })
        .getByRole("button", { name: "Send web-4 the certificate" })
        .click();
      const send = page.getByRole("dialog").filter({ hasText: "Send web-4 the certificate for own.example.org" });
      await send.waitFor();
      const sendPasskey = page.waitForResponse((r) => /AuthService\/FinishStepUp/.test(r.url()) && r.ok());
      await send.getByRole("button", { name: /^Apply plan/ }).click();
      await sendPasskey;
      await page.getByRole("button", { name: "Done", exact: true }).waitFor();
      await shoot(page, "fleet-ingress-join-sent");
      await page.getByRole("button", { name: "Done", exact: true }).click();
    } finally {
      for (const pattern of [watch, listIngress, planJoin, discard, ticket, apply, watchChange, authState, planFleet])
        await page.unroute(pattern);
      await atWidth(page, { width: 1440, height: 900 });
      await page.goto(`${origin}/domains`);
    }
  },
};
