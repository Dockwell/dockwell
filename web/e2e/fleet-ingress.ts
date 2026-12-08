// SPDX-License-Identifier: AGPL-3.0-only

// Fleet ingress (ADR 0120) on the scheduler's three servers, each with a fake Docker
// Engine of its own and a replica of the app on each. The fake engine runs no proxy
// and no private network, so the domain's reads, ListDomains and GetTrafficPath, are
// answered by hand, naming those real servers and replicas: a domain served from
// every server, its traffic path reaching the replicas on all three, then one of them
// drained, which the path shows draining and then gone. That no request fails across
// a drain is counted on real Caddy, by TestADrainedReplicaFailsNoRequestOnRealCaddy.

import type { Page, Route } from "playwright-core";

import { checkTouchTargets } from "./phone-zh.ts";
import { atWidth, onTop } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

const SEEN_WITHIN = 30_000;
const DOMAIN = "shop.example.com";
const HEALTHY = 4;
const UNHEALTHY = 5;

/** A field of a double. */
function double(field: number, value: number): Buffer {
  const b = Buffer.alloc(9);
  b[0] = (field << 3) | 1;
  b.writeDoubleLE(value, 1);
  return b;
}

const flag = (field: number, on: boolean | undefined) => (on ? number(field, 1) : Buffer.alloc(0));

export interface FleetServer {
  serverId?: string;
  serverName?: string;
}

interface Phase {
  replicas: FleetServer[];
  draining?: string;
  unhealthy?: string;
}

function encodeTrafficPath(app: string, serviceId: string, ingress: FleetServer[], phase: Phase): Buffer {
  const records = ingress.map((s, i) =>
    bytes(
      3,
      Buffer.concat([
        bytes(1, "A"),
        bytes(2, `192.0.2.${i + 10}`),
        bytes(3, s.serverId ?? ""),
        bytes(4, s.serverName ?? ""),
      ]),
    ),
  );
  const entry = Buffer.concat([bytes(1, "cloudflare"), bytes(2, "example.com"), ...records, number(6, 60)]);
  const serving = phase.replicas.filter((r) => r.serverId !== phase.draining && r.serverId !== phase.unhealthy);
  const share = serving.length > 0 ? 1 / serving.length : 0;
  const ingresses = ingress.map((s) =>
    bytes(
      3,
      Buffer.concat([
        bytes(1, s.serverId ?? ""),
        bytes(2, s.serverName ?? ""),
        number(4, 1),
        double(6, 1 / ingress.length),
      ]),
    ),
  );
  const route = bytes(
    4,
    Buffer.concat([bytes(2, app), bytes(3, serviceId), bytes(4, "production"), bytes(5, "default")]),
  );
  const replicas = phase.replicas.map((r) => {
    const draining = r.serverId === phase.draining;
    const unhealthy = r.serverId === phase.unhealthy;
    return bytes(
      5,
      Buffer.concat([
        bytes(1, app),
        bytes(2, r.serverId ?? ""),
        bytes(3, r.serverName ?? ""),
        number(5, unhealthy ? UNHEALTHY : HEALTHY),
        flag(6, draining),
        draining || unhealthy ? Buffer.alloc(0) : double(7, share),
        flag(8, !unhealthy),
      ]),
    );
  });
  return Buffer.concat([
    bytes(1, DOMAIN),
    bytes(2, entry),
    ...ingresses,
    route,
    ...replicas,
    number(6, 1),
    number(7, 1),
    number(8, 2),
    number(9, 30),
  ]);
}

/** Encodes GetTrafficPathResponse { TrafficPath path = 1; }. */
function trafficPath(app: string, serviceId: string, ingress: FleetServer[], phase: Phase): Buffer {
  return bytes(1, encodeTrafficPath(app, serviceId, ingress, phase));
}

/** Encodes ListTrafficPathsResponse { repeated TrafficPath paths = 1; }. */
function listTrafficPaths(paths: Buffer[]): Buffer {
  return Buffer.concat(paths.map((p) => bytes(1, p)));
}

function domains(app: string, env: string, ingress: FleetServer[]): Buffer {
  const route = Buffer.concat([bytes(1, "rte_shop"), bytes(2, "shop"), bytes(4, app), number(5, 80)]);
  const servers = ingress.map((s) =>
    bytes(5, Buffer.concat([bytes(1, s.serverId ?? ""), bytes(2, s.serverName ?? "")])),
  );
  const domain = Buffer.concat([
    bytes(1, DOMAIN),
    bytes(2, env),
    bytes(3, `https://${DOMAIN}`),
    bytes(4, route),
    ...servers,
    number(560, 1),
  ]);
  return bytes(1, domain);
}

export interface FleetIngressRun {
  origin: string;
  step: (what: string) => void;
  shoot: (page: Page, name: string) => Promise<void>;
  /** Fails, saying where the page overflows a phone. */
  fitsPhone: (page: Page, what: string) => Promise<void>;
  app: string;
  /** The servers the app runs a replica on, all three ingress for the domain. */
  replicas: FleetServer[];
  /** The one a drain takes its replica off. */
  drained: FleetServer;
}

/** The fleet ingress step: a domain on every server, its traffic path, and a drain. */
export async function fleetIngressStep(page: Page, run: FleetIngressRun): Promise<void> {
  const { origin, step, shoot, app, replicas, drained } = run;
  const { services } = (await (await page.request.get(`${origin}/v1/services`)).json()) as {
    services: { id: string; resource: { name: string; scope: string } }[];
  };
  const service = services.find((s) => s.resource.name === app);
  if (!service) throw new Error(`${app} isn't among the services`);
  const env = service.resource.scope;
  let phase: Phase = { replicas };
  const answer = (body: Buffer) => (route: Route) =>
    route.fulfill({ status: 200, contentType: "application/proto", body });
  const listDomains = /\/dockwell\.v1\.DomainService\/ListDomains(\?|$)/;
  const traffic = /\/dockwell\.v1\.DomainService\/GetTrafficPath(\?|$)/;
  const listTraffic = /\/dockwell\.v1\.DomainService\/ListTrafficPaths(\?|$)/;
  await page.route(listDomains, (route) => answer(domains(app, env, replicas))(route));
  await page.route(traffic, (route) => answer(trafficPath(app, service.id, replicas, phase))(route));
  await page.route(listTraffic, (route) =>
    answer(listTrafficPaths([encodeTrafficPath(app, service.id, replicas, phase)]))(route),
  );
  try {
    step("fleet ingress: a domain served from every server reaches the replicas on all three");
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/domains`);
    const row = page.getByRole("row", { name: new RegExp(DOMAIN) });
    // E4 + F14: Domains shows how the fleet domain is served directly in the Domain cell (without duplicating server names in Routes to)
    // and in the Ingress side panel.
    await row.getByText(`${replicas.length} of ${replicas.length} serving`).waitFor({ timeout: SEEN_WITHIN });
    for (const r of replicas) {
      await row
        .locator(".domains-fleet-servers")
        .getByRole("link", { name: r.serverName ?? "", exact: true })
        .waitFor();
    }
    const routesToCell = row.getByRole("cell").nth(1);
    const routesToText = await routesToCell.innerText();
    if (!routesToText.includes(app)) {
      throw new Error(`Routes to cell did not name ${app}: ${routesToText}`);
    }
    for (const r of replicas) {
      if (r.serverName && routesToText.includes(r.serverName)) {
        throw new Error(`Routes to duplicated server name ${r.serverName} on a loaded fleet domain: ${routesToText}`);
      }
    }
    await row.getByText(/Direct DNS/).waitFor();
    const ingressSide = page.getByRole("region", { name: "Ingress" });
    await ingressSide.getByText(`${replicas.length} of ${replicas.length} serving`).waitFor({ timeout: SEEN_WITHIN });

    // F13: on a phone, serving server links and Traffic path keep non-overlapping 44 px touch targets.
    await atWidth(page, { width: 390, height: 844 });
    await run.fitsPhone(page, "Domains fleet serving");
    const fleetSmall = (await checkTouchTargets(page)).filter((found) =>
      /domains-fleet|dw-ref-plain/.test(found.detail),
    );
    if (fleetSmall.length > 0) {
      throw new Error(`on Domains phone row, ${fleetSmall.map((found) => found.detail).join("; ")}`);
    }
    await atWidth(page, { width: 1440, height: 900 });
    await row.getByRole("button", { name: `Actions for ${DOMAIN}` }).click();
    await page.getByRole("menuitem", { name: "Serve from one server" }).waitFor();
    await page.getByRole("menuitem", { name: "Traffic path" }).click();
    const fromMenu = onTop(page.getByRole("dialog", { name: "Traffic path" }));
    await fromMenu.getByRole("listitem", { name: "Ingress" }).waitFor({ timeout: SEEN_WITHIN });
    await fromMenu.getByRole("button", { name: "Close" }).click();
    await row.getByRole("button", { name: "Traffic path" }).click();
    const sheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
    const ingress = sheet.getByRole("listitem", { name: "Ingress" });
    await ingress.getByText(`${replicas.length} of ${replicas.length} serving`).waitFor({ timeout: SEEN_WITHIN });
    const reached = sheet.getByRole("listitem", { name: "Replicas" });
    for (const r of replicas) await reached.getByText(r.serverName ?? "", { exact: true }).waitFor();
    await reached.getByText(`${replicas.length} of ${replicas.length} taking traffic`).waitFor();
    // Each server's name opens its page, where what's wrong with it, and the fix, are.
    for (const r of replicas) {
      const href = await reached.getByRole("link", { name: r.serverName ?? "", exact: true }).getAttribute("href");
      if (href !== `/servers/${r.serverId}`) throw new Error(`${r.serverName} in the traffic path opens ${href}`);
    }
    if ((await reached.getByText("% of requests").count()) !== replicas.length) {
      throw new Error(
        `the traffic path doesn't share requests across all ${replicas.length} replicas: ${await reached.innerText()}`,
      );
    }
    await sheet.getByText("192.0.2.10").waitFor();
    await shoot(page, "fleet-ingress-path");

    step("fleet ingress: a replica drained shows as draining, then leaves the path, and the rest take its share");
    phase = { replicas, draining: drained.serverId ?? "" };
    await reached.getByText("Draining", { exact: true }).waitFor({ timeout: SEEN_WITHIN });
    await shoot(page, "fleet-ingress-draining");
    phase = { replicas: replicas.filter((r) => r.serverId !== drained.serverId) };
    await reached
      .getByText(drained.serverName ?? "", { exact: true })
      .waitFor({ state: "detached", timeout: SEEN_WITHIN });
    await reached.getByText("50% of requests").first().waitFor();
    await shoot(page, "fleet-ingress-drained");

    step("fleet ingress: on a phone, the traffic path fits, one step under another");
    await atWidth(page, { width: 390, height: 844 });
    await run.fitsPhone(page, "The traffic path");
    // Each server's and app's name opens its page, so a finger has 44 px of it: where taps land,
    // as the phone check measures it, so a target drawn around a name counts, and a name in a
    // sentence is a word of it, not a line of its own height (#1060's review, L1).
    if ((await sheet.locator("a.traffic-server, a.traffic-name").count()) === 0) {
      throw new Error("the traffic path links no server or app names");
    }
    const small = (await checkTouchTargets(page)).filter((found) => /a\.traffic-(server|name)/.test(found.detail));
    if (small.length > 0) {
      throw new Error(`in the traffic path, ${small.map((found) => found.detail).join("; ")}`);
    }
    await shoot(page, "fleet-ingress-phone");
    await sheet.getByRole("button", { name: "Close" }).click();
    await atWidth(page, { width: 1440, height: 900 });

    step("fleet ingress: a server's page says the domain it serves and the replica on it the domain reaches");
    const kept = phase.replicas[0];
    if (!kept) throw new Error("no replica is left after the drain");
    await page.goto(`${origin}/servers/${kept.serverId}`);
    const card = page.getByRole("region", { name: "Fleet traffic" });
    const served = card.getByRole("region", { name: "Ingress" });
    await served.getByText("1 of 1 serving").waitFor({ timeout: SEEN_WITHIN });
    await served.getByText(`${Math.round(100 / replicas.length)}% of requests`).waitFor();
    const here = card.getByRole("region", { name: "Replicas" });
    await here.getByText("1 of 1 taking traffic").waitFor();
    const appHref = await here.getByRole("link", { name: app, exact: true }).getAttribute("href");
    if (appHref !== `/apps/${service.id}`) throw new Error(`${app} on the server's page opens ${appHref}`);
    await here.getByText(`50% of ${DOMAIN}`).waitFor();
    await shoot(page, "fleet-ingress-server");

    step("fleet ingress: on a phone, the server's fleet traffic fits, and each name in it takes a finger");
    await atWidth(page, { width: 390, height: 844 });
    await run.fitsPhone(page, "Fleet traffic");
    for (const target of await card.locator("a, button").all()) {
      const box = await target.boundingBox();
      if (!box || box.width < 44 || box.height < 44) {
        throw new Error(
          `"${await target.innerText()}" in Fleet traffic takes taps over ${box?.width}x${box?.height} px (< 44x44)`,
        );
      }
    }
    await shoot(page, "fleet-ingress-server-phone");
    await atWidth(page, { width: 1440, height: 900 });
    // The domain's name opens its traffic path from there.
    await served.getByRole("button", { name: DOMAIN }).click();
    const fromServer = onTop(page.getByRole("dialog", { name: "Traffic path" }));
    await fromServer.getByRole("listitem", { name: "Ingress" }).waitFor({ timeout: SEEN_WITHIN });
    await fromServer.getByRole("button", { name: "Close" }).click();

    step("fleet ingress: the drained server is still ingress, and its page lists no replica");
    await page.goto(`${origin}/servers/${drained.serverId}`);
    await card.getByRole("region", { name: "Ingress" }).getByText("1 of 1 serving").waitFor({ timeout: SEEN_WITHIN });
    if ((await card.getByRole("region", { name: "Replicas" }).count()) !== 0) {
      throw new Error(`${drained.serverName}'s page lists a fleet replica after the drain took it off`);
    }

    // E5: the app page shows each replica's traffic state (taking traffic and draining/held out) at 1440 and 390.
    step("fleet ingress: the app page shows each replica's traffic state (E5)");
    phase = { replicas, draining: drained.serverId ?? "" };
    await page.goto(`${origin}/apps/${service.id}`);
    const appReplicas = page.getByRole("region", { name: "Replicas" });
    await appReplicas
      .getByText(`${replicas.length - 1} of ${replicas.length} taking traffic`)
      .waitFor({ timeout: SEEN_WITHIN });
    await appReplicas.getByText("Taking traffic").first().waitFor();
    await appReplicas.getByText("Held out for new requests").waitFor();
    await appReplicas.getByText(`50% of ${DOMAIN}`).first().waitFor();
    // E5 + F9/F18: the app page and Traffic path agree on held-out replicas and don't offer Set up private network when mesh runs.
    step("fleet ingress: held-out replica reads the same on the app page and Traffic path (F9, F18)");
    phase = { replicas, unhealthy: drained.serverId ?? "" };
    await page.goto(`${origin}/apps/${service.id}`);
    await appReplicas.getByText("Held out · failing health check").waitFor({ timeout: SEEN_WITHIN });
    if ((await appReplicas.getByRole("button", { name: "Set up private network" }).count()) !== 0) {
      throw new Error("Replicas offered 'Set up private network' while the private network is running");
    }
    await appReplicas.getByRole("button", { name: DOMAIN }).first().click();
    const heldSheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
    const heldReplicas = heldSheet.getByRole("listitem", { name: "Replicas" });
    await heldReplicas.getByText("Held out · failing health check").waitFor({ timeout: SEEN_WITHIN });
    if ((await heldReplicas.getByText("Its own server alone reaches it").count()) !== 0) {
      throw new Error("Traffic path claimed 'Its own server alone reaches it' for a held-out replica");
    }
    await heldSheet.getByRole("button", { name: "Close" }).click();

    await atWidth(page, { width: 390, height: 844 });
    await run.fitsPhone(page, "App replicas traffic");
    await atWidth(page, { width: 1440, height: 900 });
  } finally {
    await page.unroute(listDomains);
    await page.unroute(traffic);
    await page.unroute(listTraffic);
  }
}
