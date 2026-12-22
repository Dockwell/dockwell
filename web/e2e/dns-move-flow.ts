// SPDX-License-Identifier: AGPL-3.0-only

// Moving a live fleet domain between DNS providers following public delegation
// (ADR 0138, #1156):
//   1. Steers DOCKWELL_TEST_DELEGATION against the real control plane and
//      Cloudflare/Hetzner stand-ins to verify delegation-based auto-picking
//      (no two-provider prompt when delegation tells) and fallback to asking
//      when delegation is split.
//   2. Walks a live fleet domain DNS provider move through Traffic path on
//      desktop (1440x900) and phone (390x844): Start move, separate current/new
//      provider rows, copyable nameservers, phone layout and 44 px touch
//      targets, Cancel move, re-start, Check again across split -> delegated ->
//      verified phases, Domains list move summary, and Finish move.
//   3. A stalled move's alert on Alerts names the domain and the provider, and
//      resumes or cancels it from the move's live state, or opens its Traffic
//      path; a destination nameserver that doesn't answer shows under its
//      provider (ADR 0138, section 8).
//   4. A zone move batch shows once on Domains with its fleet and single-server
//      members and one set of copyable nameservers, switches members inside
//      Traffic path, and passes 390 px phone layout and 44 px touch-target
//      checks (ADR 0138, section 8, part c).
//   5. Fleet domains fronted by a ready Hetzner Cloud load balancer or floating
//      IPv4 (with direct IPv6) move through Traffic path with their entry and
//      direct records on desktop (1440 px) and phone (390 px) (ADR 0138,
//      section 8, part e).

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import type { Page, Route } from "playwright-core";

import type { Flow } from "./flows.ts";
import { checkTouchTargets } from "./phone-zh.ts";
import { atWidth, LONG_HOSTNAME, onTop } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

function fail(message: string): never {
  throw new Error(message);
}

const HZ_TOKEN = "e2e-hetzner-token";
const CF_TOKEN = "e2e-cloudflare-token";
const HZ_NS = ["helium.ns.hetzner.de", "hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"];
const FLEET_DOMAIN = "move-fleet.example.com";
/** A domain served from one server, published through Cloudflare's proxy (ADR 0138, section 8, part b). */
const ONE_DOMAIN = "move-one.example.com";
/** A domain added mid-batch on Cloudflare that holds Copy nameservers until it joins (Z1). */
const LATE_DOMAIN = "blog.example.com";
/** A fleet domain fronted by a ready Hetzner load balancer (ADR 0138, section 8, part e). */
const CLOUD_ENTRY_DOMAIN = "move-lb.example.com";
/** A fleet domain fronted by a ready Hetzner floating IPv4 with direct IPv6 (ADR 0138, section 8, part e, E7). */
const FLOATING_ENTRY_DOMAIN = "move-fip.example.com";
const SEEN_WITHIN = 30_000;

/** A field of a double (wire type 1). */
function double(field: number, value: number): Buffer {
  const b = Buffer.alloc(9);
  b[0] = (field << 3) | 1;
  b.writeDoubleLE(value, 1);
  return b;
}

const flag = (field: number, on: boolean | undefined) => (on ? number(field, 1) : Buffer.alloc(0));

type MoveStage = "cloudflare" | "dual_published" | "split" | "delegated" | "quiet_wait" | "verified" | "hetzner";

interface MoveFixture {
  stage: MoveStage;
  envId: string;
  serverId: string;
  serverName: string;
}

function encodeEntry(provider: string, kind: string, zone: string, serverId: string, serverName: string): Buffer {
  const rec1 = bytes(
    3,
    Buffer.concat([bytes(1, "A"), bytes(2, "203.0.113.10"), bytes(3, serverId), bytes(4, serverName)]),
  );
  const rec2 = bytes(
    3,
    Buffer.concat([bytes(1, "A"), bytes(2, "198.51.100.20"), bytes(3, "srv_peer"), bytes(4, "edge-2")]),
  );
  return Buffer.concat([bytes(1, provider), bytes(2, zone), rec1, rec2, number(6, 60), bytes(9, kind)]);
}

function encodeTimestamp(date: Date): Buffer {
  const seconds = Math.floor(date.getTime() / 1000);
  return number(1, seconds);
}

function encodeDnsMove(f: MoveFixture): Buffer | undefined {
  if (f.stage === "cloudflare" || f.stage === "hetzner") return undefined;
  const destEntry = encodeEntry("hetzner", "hetzner", "example.com", f.serverId, f.serverName);
  const phase = f.stage === "verified" || f.stage === "quiet_wait" ? 4 : f.stage === "delegated" ? 3 : 2; // VERIFIED=4, DELEGATED=3, DUAL_PUBLISHED=2
  const split = f.stage === "split";
  const detailCode =
    f.stage === "split"
      ? 11 // DELEGATION_SPLIT
      : f.stage === "delegated"
        ? 20 // AUTH_MISSING_ADDRESS
        : f.stage === "quiet_wait"
          ? 22 // QUIET_WAIT
          : 0;
  const finishReadyAt =
    f.stage === "quiet_wait"
      ? bytes(22, encodeTimestamp(new Date(Date.now() + 28 * 3600 * 1000 + 5 * 60 * 1000)))
      : Buffer.alloc(0);
  return Buffer.concat([
    number(1, phase),
    bytes(2, "cloudflare"),
    bytes(3, "cloudflare"),
    bytes(4, "example.com"),
    bytes(5, "hetzner"),
    bytes(6, "hetzner"),
    bytes(7, "example.com"),
    number(8, 4), // ROUTE_WAY_OWN_HTTPS
    bytes(9, destEntry),
    ...HZ_NS.map((ns) => bytes(10, ns)),
    flag(12, split),
    flag(14, f.stage === "dual_published"), // can_cancel
    flag(15, f.stage === "verified"), // can_finish
    finishReadyAt,
    detailCode ? number(24, detailCode) : Buffer.alloc(0),
    f.stage === "delegated" ? bytes(25, "oxygen.ns.hetzner.com") : Buffer.alloc(0),
    f.stage === "delegated" ? bytes(26, "A") : Buffer.alloc(0),
    f.stage === "delegated" ? bytes(27, "198.51.100.20") : Buffer.alloc(0),
    // A destination nameserver that lacks edge-2's address while delegation is there (ADR 0138, section 8).
    f.stage === "delegated"
      ? bytes(
          32,
          Buffer.concat([
            number(1, 2), // SIDE_DESTINATION
            bytes(2, "hetzner"),
            bytes(3, "hetzner"),
            number(4, 20), // AUTH_MISSING_ADDRESS
            bytes(5, "oxygen.ns.hetzner.com"),
            bytes(6, "A"),
            bytes(7, "198.51.100.20"),
            bytes(8, "srv_peer"),
            bytes(9, "edge-2"),
          ]),
        )
      : Buffer.alloc(0),
    // Single-domain DNS-01 certificate renewal handoff (ADR 0138, section 8, part d1).
    bytes(
      33,
      f.stage === "delegated" || f.stage === "quiet_wait" || f.stage === "verified"
        ? Buffer.concat([bytes(1, "hetzner"), bytes(2, "hetzner"), number(3, 2), flag(4, true)])
        : f.stage === "split"
          ? Buffer.concat([bytes(1, "cloudflare"), bytes(2, "cloudflare"), number(3, 4)])
          : Buffer.concat([bytes(1, "cloudflare"), bytes(2, "cloudflare"), number(3, 1)]),
    ),
  ]);
}

/** One firing alert of a move waiting on its registrar, as ListAlerts says it. */
function encodeStalledMoveAlert(): Buffer {
  const opened = bytes(14, encodeTimestamp(new Date(Date.now() - 25 * 3600 * 1000)));
  const alert = Buffer.concat([
    bytes(1, "alt_move"),
    bytes(2, "alr_move"),
    bytes(3, "dns-move-stalled"),
    number(4, 660), // CONDITION_DNS_MOVE_STALLED
    number(5, 1), // SEVERITY_WARNING
    number(6, 1), // ALERT_STATE_FIRING
    bytes(7, `${FLEET_DOMAIN} waits for its nameservers to point at Hetzner`),
    bytes(11, FLEET_DOMAIN),
    bytes(12, FLEET_DOMAIN),
    bytes(13, `/domains?traffic=${FLEET_DOMAIN}`),
    opened,
    bytes(18, "dns_move_nameservers"),
    bytes(19, "Hetzner"),
  ]);
  return Buffer.concat([bytes(1, alert), number(3, 1)]);
}

function encodeTrafficPath(f: MoveFixture, inBatch = false, unjoined = false, handedOff = false): Buffer {
  const activeProv = !inBatch && f.stage === "hetzner" ? "hetzner" : "cloudflare";
  const entry = encodeEntry(activeProv, activeProv, "example.com", f.serverId, f.serverName);
  const ingress = [
    bytes(3, Buffer.concat([bytes(1, f.serverId), bytes(2, f.serverName), number(4, 1), double(6, 0.5)])),
    bytes(3, Buffer.concat([bytes(1, "srv_peer"), bytes(2, "edge-2"), number(4, 1), double(6, 0.5)])),
  ];
  const route = bytes(4, Buffer.concat([bytes(2, "web"), bytes(4, "production"), bytes(5, "default")]));
  const replicas = [
    bytes(
      5,
      Buffer.concat([
        bytes(1, "web"),
        bytes(2, f.serverId),
        bytes(3, f.serverName),
        number(5, 4),
        double(7, 0.5),
        flag(8, true),
      ]),
    ),
    bytes(
      5,
      Buffer.concat([
        bytes(1, "web"),
        bytes(2, "srv_peer"),
        bytes(3, "edge-2"),
        number(5, 4),
        double(7, 0.5),
        flag(8, true),
      ]),
    ),
  ];
  const dnsMove = inBatch ? encodeBatchDnsMove(f, false, unjoined, handedOff) : encodeDnsMove(f);
  return Buffer.concat([
    bytes(1, FLEET_DOMAIN),
    bytes(2, entry),
    ...ingress,
    route,
    ...replicas,
    number(6, 1),
    number(7, 1),
    number(8, 2),
    number(9, 30),
    bytes(651, f.envId),
    dnsMove ? bytes(660, dnsMove) : Buffer.alloc(0),
  ]);
}

function encodeWildcardRenewal(handedOff: boolean): Buffer {
  return Buffer.concat([
    bytes(1, handedOff ? "hetzner" : "cloudflare"),
    bytes(2, handedOff ? "hetzner" : "cloudflare"),
    number(3, handedOff ? 2 : 1), // DELEGATED_TO_DESTINATION=2, ON_SOURCE=1
    ...(handedOff ? [flag(4, true)] : []),
    bytes(5, "example-wild"),
    bytes(6, "*.example.com"),
  ]);
}

/** Encodes a TrafficDnsMoveBatch (ADR 0138, section 8, parts c & d2) covering FLEET_DOMAIN, ONE_DOMAIN, (once joined) LATE_DOMAIN, and *.example.com. */
function encodeZoneBatch(unjoined: boolean, handedOff = false): Buffer {
  const memberPhase = handedOff ? 4 : 2; // VERIFIED=4, DUAL_PUBLISHED=2
  const fleetMember = Buffer.concat([
    bytes(1, FLEET_DOMAIN),
    number(2, memberPhase),
    ...(!handedOff ? [flag(5, true)] : []), // can_cancel
  ]);
  const oneMember = Buffer.concat([
    bytes(1, ONE_DOMAIN),
    number(2, memberPhase),
    flag(3, true), // one_server
    ...(!handedOff ? [flag(5, true)] : []), // can_cancel
  ]);
  const lateMember = Buffer.concat([
    bytes(1, LATE_DOMAIN),
    number(2, memberPhase),
    flag(3, true), // one_server
    ...(!handedOff ? [flag(5, true)] : []), // can_cancel
  ]);
  const wildcardCert = Buffer.concat([
    bytes(1, "example-wild"),
    bytes(2, "*.example.com"),
    bytes(3, encodeWildcardRenewal(handedOff)),
  ]);
  const quietEnd = new Date(Date.now() + 28 * 3600 * 1000);
  return Buffer.concat([
    bytes(1, "dmb_e2e"),
    bytes(2, "example.com"),
    bytes(3, "cloudflare"),
    bytes(4, "cloudflare"),
    bytes(5, "hetzner"),
    bytes(6, "hetzner"),
    number(7, memberPhase),
    bytes(8, fleetMember),
    bytes(8, oneMember),
    ...(unjoined ? [] : [bytes(8, lateMember)]),
    ...(!handedOff ? [flag(11, true)] : []), // can_cancel
    flag(15, true), // can_act
    ...(unjoined
      ? [
          bytes(16, LATE_DOMAIN), // unjoined_domains
          number(24, 42), // detail_code = DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_DOMAINS
          flag(29, true), // can_join
          number(30, 1), // joinable_unjoined
        ]
      : handedOff
        ? [bytes(12, encodeTimestamp(quietEnd))] // finish_ready_at (quiet wait)
        : HZ_NS.map((ns) => bytes(18, ns))),
    bytes(40, wildcardCert),
  ]);
}

function encodeBatchDnsMove(f: MoveFixture, oneServer: boolean, unjoined: boolean, handedOff = false): Buffer {
  const destEntry = oneServer
    ? Buffer.concat([
        bytes(1, "hetzner"),
        bytes(2, "example.com"),
        bytes(
          3,
          Buffer.concat([bytes(1, "A"), bytes(2, "203.0.113.10"), bytes(3, f.serverId), bytes(4, f.serverName)]),
        ),
        number(6, 60),
        bytes(9, "hetzner"),
      ])
    : encodeEntry("hetzner", "hetzner", "example.com", f.serverId, f.serverName);
  return Buffer.concat([
    number(1, handedOff ? 4 : 2), // VERIFIED=4, DUAL_PUBLISHED=2
    bytes(2, "cloudflare"),
    bytes(3, "cloudflare"),
    bytes(4, "example.com"),
    bytes(5, "hetzner"),
    bytes(6, "hetzner"),
    bytes(7, "example.com"),
    number(8, 4), // ROUTE_WAY_OWN_HTTPS
    bytes(9, destEntry),
    ...(!unjoined && !handedOff ? HZ_NS.map((ns) => bytes(10, ns)) : []),
    ...(!handedOff ? [flag(14, true)] : []), // can_cancel
    bytes(33, encodeWildcardRenewal(handedOff)),
    bytes(34, encodeZoneBatch(unjoined, handedOff)),
  ]);
}

/** The traffic path of a domain served from one server, proxied at Cloudflare. */
function encodeOneServerPath(f: MoveFixture, inBatch = false, unjoined = false, handedOff = false): Buffer {
  const rec = bytes(
    3,
    Buffer.concat([bytes(1, "A"), bytes(2, "203.0.113.10"), bytes(3, f.serverId), bytes(4, f.serverName)]),
  );
  const entry = Buffer.concat([
    bytes(1, "cloudflare"),
    bytes(2, "example.com"),
    rec,
    flag(5, true),
    bytes(9, "cloudflare"),
  ]);
  return Buffer.concat([
    bytes(1, ONE_DOMAIN),
    bytes(2, entry),
    bytes(3, Buffer.concat([bytes(1, f.serverId), bytes(2, f.serverName), number(4, 1)])),
    bytes(4, Buffer.concat([bytes(2, "web"), bytes(4, "production"), bytes(5, "default")])),
    bytes(651, f.envId),
    inBatch ? bytes(660, encodeBatchDnsMove(f, true, unjoined, handedOff)) : Buffer.alloc(0),
    flag(662, true), // one_server
  ]);
}

/** The traffic path of a fleet domain fronted by a ready Hetzner load balancer (ADR 0138, section 8, part e). */
function encodeCloudEntryPath(f: MoveFixture, moving: boolean): Buffer {
  const mkEntry = (provider: string, kind: string) =>
    Buffer.concat([
      bytes(1, provider),
      bytes(2, "example.com"),
      bytes(3, Buffer.concat([bytes(1, "A"), bytes(2, "198.51.100.50")])),
      bytes(3, Buffer.concat([bytes(1, "AAAA"), bytes(2, "2001:db8::50")])),
      number(6, 60),
      bytes(9, kind),
    ]);
  const cloudEntry = Buffer.concat([
    bytes(1, "hetzner"),
    bytes(2, CLOUD_ENTRY_DOMAIN),
    bytes(3, "fsn1"),
    bytes(4, "web"),
    bytes(6, "198.51.100.50"),
    bytes(6, "2001:db8::50"),
  ]);
  const ingress = [
    bytes(3, Buffer.concat([bytes(1, f.serverId), bytes(2, f.serverName), number(4, 1), double(6, 0.5)])),
    bytes(3, Buffer.concat([bytes(1, "srv_peer"), bytes(2, "edge-2"), number(4, 1), double(6, 0.5)])),
  ];
  const route = bytes(4, Buffer.concat([bytes(2, "web"), bytes(4, "production"), bytes(5, "default")]));
  const replicas = [
    bytes(
      5,
      Buffer.concat([
        bytes(1, "web"),
        bytes(2, f.serverId),
        bytes(3, f.serverName),
        number(5, 4),
        double(7, 0.5),
        flag(8, true),
      ]),
    ),
    bytes(
      5,
      Buffer.concat([
        bytes(1, "web"),
        bytes(2, "srv_peer"),
        bytes(3, "edge-2"),
        number(5, 4),
        double(7, 0.5),
        flag(8, true),
      ]),
    ),
  ];
  const dnsMove = moving
    ? Buffer.concat([
        number(1, 2), // DUAL_PUBLISHED
        bytes(2, "cloudflare"),
        bytes(3, "cloudflare"),
        bytes(4, "example.com"),
        bytes(5, "hetzner"),
        bytes(6, "hetzner"),
        bytes(7, "example.com"),
        number(8, 4), // ROUTE_WAY_OWN_HTTPS
        bytes(9, mkEntry("hetzner", "hetzner")),
        ...HZ_NS.map((ns) => bytes(10, ns)),
        flag(14, true), // can_cancel
        bytes(33, Buffer.concat([bytes(1, "cloudflare"), bytes(2, "cloudflare"), number(3, 1)])),
      ])
    : undefined;
  return Buffer.concat([
    bytes(1, CLOUD_ENTRY_DOMAIN),
    bytes(2, mkEntry("cloudflare", "cloudflare")),
    ...ingress,
    route,
    ...replicas,
    number(6, 1),
    number(7, 1),
    number(8, 2),
    number(9, 30),
    bytes(610, cloudEntry),
    bytes(651, f.envId),
    dnsMove ? bytes(660, dnsMove) : Buffer.alloc(0),
  ]);
}

/** The traffic path of a fleet domain fronted by a ready Hetzner floating IPv4 with direct IPv6 (ADR 0138, section 8, part e, E7). */
function encodeFloatingEntryPath(f: MoveFixture, moving: boolean): Buffer {
  const mkEntry = (provider: string, kind: string) =>
    Buffer.concat([
      bytes(1, provider),
      bytes(2, "example.com"),
      bytes(3, Buffer.concat([bytes(1, "A"), bytes(2, "198.51.100.51")])),
      bytes(3, Buffer.concat([bytes(1, "AAAA"), bytes(2, "2001:db8::10"), bytes(3, "srv_peer"), bytes(4, "edge-2")])),
      number(6, 60),
      bytes(9, kind),
    ]);
  const cloudEntry = Buffer.concat([
    bytes(1, "hetzner"),
    bytes(2, FLOATING_ENTRY_DOMAIN),
    bytes(3, "fsn1"),
    bytes(4, "web"),
    flag(5, true), // floating_ip = true
    bytes(6, "198.51.100.51"),
  ]);
  const ingress = [
    bytes(3, Buffer.concat([bytes(1, f.serverId), bytes(2, f.serverName), number(4, 1), double(6, 0.5)])),
    bytes(3, Buffer.concat([bytes(1, "srv_peer"), bytes(2, "edge-2"), number(4, 1), double(6, 0.5)])),
  ];
  const route = bytes(4, Buffer.concat([bytes(2, "web"), bytes(4, "production"), bytes(5, "default")]));
  const replicas = [
    bytes(
      5,
      Buffer.concat([
        bytes(1, "web"),
        bytes(2, f.serverId),
        bytes(3, f.serverName),
        number(5, 4),
        double(7, 0.5),
        flag(8, true),
      ]),
    ),
    bytes(
      5,
      Buffer.concat([
        bytes(1, "web"),
        bytes(2, "srv_peer"),
        bytes(3, "edge-2"),
        number(5, 4),
        double(7, 0.5),
        flag(8, true),
      ]),
    ),
  ];
  const dnsMove = moving
    ? Buffer.concat([
        number(1, 2), // DUAL_PUBLISHED
        bytes(2, "cloudflare"),
        bytes(3, "cloudflare"),
        bytes(4, "example.com"),
        bytes(5, "hetzner"),
        bytes(6, "hetzner"),
        bytes(7, "example.com"),
        number(8, 4), // ROUTE_WAY_OWN_HTTPS
        bytes(9, mkEntry("hetzner", "hetzner")),
        ...HZ_NS.map((ns) => bytes(10, ns)),
        flag(14, true), // can_cancel
        bytes(33, Buffer.concat([bytes(1, "cloudflare"), bytes(2, "cloudflare"), number(3, 1)])),
      ])
    : undefined;
  return Buffer.concat([
    bytes(1, FLOATING_ENTRY_DOMAIN),
    bytes(2, mkEntry("cloudflare", "cloudflare")),
    ...ingress,
    route,
    ...replicas,
    number(6, 1),
    number(7, 1),
    number(8, 2),
    number(9, 30),
    bytes(610, cloudEntry),
    bytes(651, f.envId),
    dnsMove ? bytes(660, dnsMove) : Buffer.alloc(0),
  ]);
}

function encodeFleetDomains(f: MoveFixture): Buffer {
  const route = Buffer.concat([bytes(1, "rte_move"), bytes(2, "move"), bytes(4, "web"), number(5, 8080)]);
  const srv1 = bytes(5, Buffer.concat([bytes(1, f.serverId), bytes(2, f.serverName)]));
  const srv2 = bytes(5, Buffer.concat([bytes(1, "srv_peer"), bytes(2, "edge-2")]));
  const domain = Buffer.concat([
    bytes(1, FLEET_DOMAIN),
    bytes(2, f.envId),
    bytes(3, `https://${FLEET_DOMAIN}`),
    bytes(4, route),
    srv1,
    srv2,
    number(560, 1),
  ]);
  // Proxied at Cloudflare from one server: route.publish (113) is way PROXY (1 = 3) through cloudflare (3).
  const oneRoute = Buffer.concat([
    bytes(1, "rte_one"),
    bytes(2, "one"),
    bytes(4, "web"),
    number(5, 8080),
    bytes(113, Buffer.concat([number(1, 3), bytes(3, "cloudflare")])),
  ]);
  const one = Buffer.concat([
    bytes(1, ONE_DOMAIN),
    bytes(2, f.envId),
    bytes(3, `https://${ONE_DOMAIN}`),
    bytes(4, oneRoute),
    srv1,
  ]);
  const cloudRoute = Buffer.concat([bytes(1, "rte_lb"), bytes(2, "lb"), bytes(4, "web"), number(5, 8080)]);
  const cloudDom = Buffer.concat([
    bytes(1, CLOUD_ENTRY_DOMAIN),
    bytes(2, f.envId),
    bytes(3, `https://${CLOUD_ENTRY_DOMAIN}`),
    bytes(4, cloudRoute),
    srv1,
    srv2,
    number(560, 1),
  ]);
  const fipRoute = Buffer.concat([bytes(1, "rte_fip"), bytes(2, "fip"), bytes(4, "web"), number(5, 8080)]);
  const fipDom = Buffer.concat([
    bytes(1, FLOATING_ENTRY_DOMAIN),
    bytes(2, f.envId),
    bytes(3, `https://${FLOATING_ENTRY_DOMAIN}`),
    bytes(4, fipRoute),
    srv1,
    srv2,
    number(560, 1),
  ]);
  return Buffer.concat([bytes(1, domain), bytes(1, one), bytes(1, cloudDom), bytes(1, fipDom)]);
}

function encodePlanChange(
  id: string,
  envId: string,
  summary: string,
  applied: boolean,
  noteReason: string,
  noteMessage: string,
  noteNames: string[],
): Buffer {
  const note = Buffer.concat([
    bytes(1, noteReason),
    bytes(2, noteMessage),
    ...noteNames.map((n) => bytes(4, n)),
    flag(7, true),
  ]);
  const resRef = Buffer.concat([bytes(1, "route"), bytes(2, envId), bytes(3, "move")]);
  const plannedRes = Buffer.concat([bytes(1, "rte_move"), bytes(2, resRef), number(3, 3)]); // PLAN_ACTION_UPDATE=3
  const planSummary = number(2, 1); // change=1
  const plan = Buffer.concat([bytes(1, `fp-${id}`), bytes(2, planSummary), bytes(3, plannedRes), bytes(8, note)]);
  const change = Buffer.concat([
    bytes(1, id),
    bytes(2, summary),
    number(3, applied ? 3 : 1), // APPLIED=3, PLANNED=1
    bytes(7, plan),
  ]);
  return bytes(1, change);
}

async function fitsPhone(page: Page, what: string): Promise<void> {
  const wide = await page.evaluate(() => document.documentElement.scrollWidth);
  if (wide <= 390) return;
  const past = await page.evaluate(() =>
    [...document.querySelectorAll("main *, [role='dialog'] *")]
      .filter((el) => el.getBoundingClientRect().right > 391)
      .slice(-3)
      .map((el) => `${el.tagName.toLowerCase()}.${[...el.classList].join(".")} "${el.textContent?.slice(0, 40)}"`)
      .join("; "),
  );
  fail(`${what} is ${wide} px wide on a 390 px phone: ${past}`);
}

export const flow: Flow = {
  // Runs right after hetzner-dns-flow.ts (99.8).
  order: 99.9,
  shard: 1,
  run: async (page, { bin, data, origin, step, shoot }) => {
    const delBase = process.env["DOCKWELL_TEST_DELEGATION"];
    const hzBase = process.env["DOCKWELL_TEST_HETZNER"];
    const cfBase = process.env["DOCKWELL_TEST_CLOUDFLARE"];
    if (!delBase || !hzBase || !cfBase) {
      step("DNS move: stand-ins are not all set here, so skipping");
      return;
    }

    const setDelegation = async (body: Record<string, unknown>) => {
      const resp = await fetch(`${delBase}/delegation`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      if (!resp.ok) fail(`delegation stand-in POST /delegation returned ${resp.status}`);
    };
    const resetDelegation = async () => {
      await fetch(`${delBase}/reset`, { method: "POST" }).catch(() => {});
    };

    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/settings/integrations`);
    const section = page.getByRole("region", { name: "DNS and proxies" });
    await section.waitFor({ timeout: 20_000 });

    const plan = page.locator(".plan-sheet");
    const applyTopPlan = async () => {
      const apply = plan.getByRole("button", { name: /Apply plan/ });
      await apply.waitFor({ timeout: 15_000 });
      await apply.click();
      await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
      await plan.getByRole("button", { name: "Done" }).click();
    };

    let seededCf = false;
    let seededHz = false;

    const cfCard = section.getByRole("article", { name: "Cloudflare", exact: true });
    // The section appears before its DNS provider query has filled the cards.
    await cfCard.waitFor({ timeout: 20_000 });
    if ((await cfCard.getByText("Not connected").count()) > 0) {
      step("DNS move: connect Cloudflare for example.com");
      await cfCard.getByRole("button", { name: "Connect" }).click();
      const cfSheet = page.getByRole("dialog", { name: "Connect Cloudflare" });
      await cfSheet.waitFor();
      await cfSheet.getByLabel("API token", { exact: true }).fill(CF_TOKEN);
      await cfSheet.getByText("Token works · pick its zones").waitFor({ timeout: 30_000 });
      await cfSheet.getByRole("checkbox", { name: "example.com", exact: true }).check();
      await cfSheet.getByText("Can write DNS for example.com").waitFor({ timeout: 30_000 });
      await cfSheet.getByRole("button", { name: "Review plan" }).click();
      await applyTopPlan();
      await cfCard.getByText("Connected").waitFor({ timeout: 15_000 });
      seededCf = true;
    }

    if ((await section.getByRole("article", { name: "Hetzner DNS" }).count()) === 0) {
      step("DNS move: connect Hetzner DNS for example.com");
      const hzCloud = section.getByRole("article", { name: "Hetzner Cloud" });
      await hzCloud.getByRole("button", { name: /Connect DNS|Use for DNS/ }).click();
      const hzSheet = page.getByRole("dialog", { name: "Connect Hetzner DNS" });
      await hzSheet.waitFor();
      await hzSheet.getByLabel("API token", { exact: true }).fill(HZ_TOKEN);
      await hzSheet.getByText("Token works · pick its zones").waitFor({ timeout: 30_000 });
      await hzSheet.getByRole("checkbox", { name: "example.com", exact: true }).check();
      await hzSheet.getByText("Can write DNS for example.com").waitFor({ timeout: 30_000 });
      await hzSheet.getByRole("button", { name: "Review plan" }).click();
      await applyTopPlan();
      await section.getByRole("article", { name: "Hetzner DNS" }).getByText("Connected").waitFor({ timeout: 15_000 });
      seededHz = true;
    }

    const cli = (...args: string[]) =>
      execFileSync(bin, [...args, "--data-dir", data], {
        encoding: "utf8",
        env: {
          ...process.env,
          USER: "mira",
          DOCKWELL_URL: "",
          DOCKWELL_TOKEN: "",
          XDG_CONFIG_HOME: join(data, "cli-dns-move"),
        },
      });
    cli("login", "--local");
    const serversResp = (await (await page.request.get(`${origin}/v1/servers`)).json()) as {
      servers?: { id: string; name: string }[];
    };
    const server = serversResp.servers?.find((s) => s.name === LONG_HOSTNAME) ?? serversResp.servers?.[0];
    if (!server) fail("DNS move flow needs the control server");
    cli("servers", "set-public-address", server.id, "--address", "203.0.113.10", "--yes");

    try {
      // Part 1: Real backend split fallback vs delegation auto-picking.
      const envRes = (await (await page.request.get(`${origin}/v1/resources?kind=environment`)).json()) as {
        resources?: { id: string; resource?: { scope?: string } }[];
      };
      const firstEnv = envRes.resources?.[0];
      const projectId = firstEnv?.resource?.scope ?? "";
      const envId = firstEnv?.id ?? "env_default";

      step("DNS move: split public delegation falls back to asking the operator");
      await setDelegation({ zone: "example.com", state: "split" });
      await page.goto(`${origin}/websites`);
      await page.getByRole("link", { name: "New website" }).click();
      const siteSheet = page.getByRole("dialog", { name: "New website" });
      await siteSheet.waitFor();
      await siteSheet.getByRole("textbox", { name: "Subdomain" }).fill("del-split");
      await siteSheet.getByText(/More than one DNS provider holds example\.com/).waitFor({ timeout: 30_000 });
      await siteSheet.getByRole("button", { name: "Cancel" }).click();

      // Switch the stand-in to Hetzner now so Part 2 runs while the 15 s
      // interactive negative delegation cache (D20) expires naturally.
      await setDelegation({ zone: "example.com", state: "agreed", nameservers: HZ_NS });

      // Part 2: Live fleet domain DNS provider move UX on desktop (1440x900) and phone (390x844).
      step("DNS move: live fleet domain move through Traffic path on desktop and phone");
      const fixture: MoveFixture = {
        stage: "cloudflare",
        envId,
        serverId: server.id,
        serverName: server.name,
      };
      let pendingAction: "start" | "cancel" | "finish" | "join" | "cloud_start" | "fip_start" = "start";
      let pendingChange = {
        id: "chg_move_1",
        summary: `Start moving ${FLEET_DOMAIN} DNS from Cloudflare to Hetzner`,
        reason: "dns_move_start",
        message: `Writes matching records for ${FLEET_DOMAIN} at Hetzner while keeping Cloudflare live.`,
        names: [FLEET_DOMAIN, "Cloudflare", "Hetzner", "example.com", ...HZ_NS],
      };

      const answer = (body: Buffer) => (route: Route) =>
        route.fulfill({ status: 200, contentType: "application/proto", body });
      const watchRe = /\/dockwell\.v1\.ServerService\/WatchServers(\?|$)/;
      const listDomainsRe = /\/dockwell\.v1\.DomainService\/ListDomains(\?|$)/;
      const listTrafficRe = /\/dockwell\.v1\.DomainService\/ListTrafficPaths(\?|$)/;
      const getTrafficRe = /\/dockwell\.v1\.DomainService\/GetTrafficPath(\?|$)/;
      const planMoveRe = /\/dockwell\.v1\.DomainService\/PlanDnsProviderMove(\?|$)/;
      const applyChangeRe = /\/dockwell\.v1\.ChangeService\/ApplyChange(\?|$)/;
      const watchChangeRe = /\/dockwell\.v1\.ChangeService\/WatchChange(\?|$)/;
      const listAlertsRe = /\/dockwell\.v1\.AlertService\/ListAlerts(\?|$)/;
      let pendingApplied = false;

      const frame = (payload: Buffer, flagByte = 0) => {
        const header = Buffer.alloc(5);
        header[0] = flagByte;
        header.writeUInt32BE(payload.length, 1);
        return Buffer.concat([header, payload]);
      };
      const connected = (id: string, serverName: string) =>
        frame(bytes(1, Buffer.concat([bytes(1, id), bytes(2, serverName), number(4, 1)])));
      await page.route(watchRe, (route) =>
        route.fulfill({
          contentType: "application/connect+proto",
          body: Buffer.concat([
            connected(fixture.serverId, fixture.serverName),
            connected("srv_peer", "edge-2"),
            frame(number(3, 1)),
            frame(Buffer.from("{}"), 2),
          ]),
        }),
      );
      let batchMode = false;
      let batchUnjoined = false;
      let batchHandedOff = false;
      let cloudEntryMoving = false;
      let floatingEntryMoving = false;
      await page.route(listDomainsRe, (route) => answer(encodeFleetDomains(fixture))(route));
      await page.route(listTrafficRe, (route) =>
        answer(
          batchMode
            ? Buffer.concat([
                bytes(1, encodeTrafficPath(fixture, true, batchUnjoined, batchHandedOff)),
                bytes(1, encodeOneServerPath(fixture, true, batchUnjoined, batchHandedOff)),
                bytes(1, encodeCloudEntryPath(fixture, cloudEntryMoving)),
                bytes(1, encodeFloatingEntryPath(fixture, floatingEntryMoving)),
                bytes(2, encodeZoneBatch(batchUnjoined, batchHandedOff)),
              ])
            : Buffer.concat([
                bytes(1, encodeTrafficPath(fixture)),
                bytes(1, encodeCloudEntryPath(fixture, cloudEntryMoving)),
                bytes(1, encodeFloatingEntryPath(fixture, floatingEntryMoving)),
              ]),
        )(route),
      );
      await page.route(getTrafficRe, (route) => {
        let reqBuf = route.request().postDataBuffer();
        if (!reqBuf) {
          const msg = new URL(route.request().url()).searchParams.get("message");
          if (msg) reqBuf = Buffer.from(msg, "base64url");
        }
        if (reqBuf?.includes(Buffer.from(ONE_DOMAIN))) {
          return answer(bytes(1, encodeOneServerPath(fixture, batchMode, batchUnjoined, batchHandedOff)))(route);
        }
        if (reqBuf?.includes(Buffer.from(CLOUD_ENTRY_DOMAIN))) {
          return answer(bytes(1, encodeCloudEntryPath(fixture, cloudEntryMoving)))(route);
        }
        if (reqBuf?.includes(Buffer.from(FLOATING_ENTRY_DOMAIN))) {
          return answer(bytes(1, encodeFloatingEntryPath(fixture, floatingEntryMoving)))(route);
        }
        // check_dns_move is field 2 (tag 0x10, value 1).
        const isForceCheck = Boolean(reqBuf?.includes(Buffer.from([0x10, 0x01])));
        if (isForceCheck && !batchMode) {
          if (fixture.stage === "dual_published") fixture.stage = "split";
          else if (fixture.stage === "split") fixture.stage = "delegated";
          else if (fixture.stage === "delegated") fixture.stage = "quiet_wait";
          else if (fixture.stage === "quiet_wait") fixture.stage = "verified";
        }
        return answer(bytes(1, encodeTrafficPath(fixture, batchMode, batchUnjoined, batchHandedOff)))(route);
      });
      // Include a guarded destination for this same apex. Traffic path must
      // refuse to offer it even though it covers every member of the move.
      const providersRe = /\/dockwell\.v1\.DomainService\/ListDnsProviders(\?|$)/;
      let guardedCandidate = false;
      await page.route(providersRe, async (route) => {
        const response = await route.fetch();
        const primary = Buffer.concat([
          bytes(1, "dnp_primary"),
          bytes(2, "primary"),
          bytes(3, "rfc2136"),
          bytes(4, "example.com"),
        ]);
        guardedCandidate = true;
        await route.fulfill({ response, body: Buffer.concat([await response.body(), bytes(1, primary)]) });
      });
      await page.route(planMoveRe, (route) => {
        const post = route.request().postDataBuffer();
        // action is field 2 (tag 0x10): START=1, CANCEL=2, FINISH=3, JOIN_BATCH=7
        if (post?.includes(Buffer.from([0x10, 0x07]))) {
          pendingAction = "join";
          pendingChange = {
            id: "chg_move_join",
            summary: "Add 1 domain to example.com DNS move to Hetzner",
            reason: "dns_move_start",
            message: `Writes matching records for ${LATE_DOMAIN} at Hetzner and joins example.com's move.`,
            names: [LATE_DOMAIN, "Cloudflare", "Hetzner", "example.com"],
          };
          pendingApplied = false;
          return answer(
            encodePlanChange(
              pendingChange.id,
              fixture.envId,
              pendingChange.summary,
              false,
              pendingChange.reason,
              pendingChange.message,
              pendingChange.names,
            ),
          )(route);
        }
        // Ready Hetzner Floating IPv4 + direct IPv6 entry move Start (ADR 0138, section 8, part e, E7).
        if (post?.includes(Buffer.from(FLOATING_ENTRY_DOMAIN))) {
          pendingAction = "fip_start";
          pendingChange = {
            id: "chg_move_fip_start",
            summary: `Start moving ${FLOATING_ENTRY_DOMAIN} DNS from Cloudflare to Hetzner`,
            reason: "dns_move_start",
            message: `Writes matching records for ${FLOATING_ENTRY_DOMAIN} at Hetzner while keeping Cloudflare live.`,
            names: [FLOATING_ENTRY_DOMAIN, "Cloudflare", "Hetzner", "example.com", ...HZ_NS],
          };
          pendingApplied = false;
          return answer(
            encodePlanChange(
              pendingChange.id,
              fixture.envId,
              pendingChange.summary,
              false,
              pendingChange.reason,
              pendingChange.message,
              pendingChange.names,
            ),
          )(route);
        }
        // Ready Hetzner Cloud entry move Start (ADR 0138, section 8, part e).
        if (post?.includes(Buffer.from(CLOUD_ENTRY_DOMAIN))) {
          pendingAction = "cloud_start";
          pendingChange = {
            id: "chg_move_cloud_start",
            summary: `Start moving ${CLOUD_ENTRY_DOMAIN} DNS from Cloudflare to Hetzner`,
            reason: "dns_move_start",
            message: `Writes matching records for ${CLOUD_ENTRY_DOMAIN} at Hetzner while keeping Cloudflare live.`,
            names: [CLOUD_ENTRY_DOMAIN, "Cloudflare", "Hetzner", "example.com", ...HZ_NS],
          };
          pendingApplied = false;
          return answer(
            encodePlanChange(
              pendingChange.id,
              fixture.envId,
              pendingChange.summary,
              false,
              pendingChange.reason,
              pendingChange.message,
              pendingChange.names,
            ),
          )(route);
        }
        // Leaving Cloudflare's proxy is its own review line (section 8, decision 1).
        if (post?.includes(Buffer.from(ONE_DOMAIN)))
          return answer(
            encodePlanChange(
              "chg_move_one",
              fixture.envId,
              `Start moving ${ONE_DOMAIN} DNS from Cloudflare to Hetzner`,
              false,
              "dns_move_unproxy",
              `${ONE_DOMAIN} leaves Cloudflare's proxy for DNS-only records at Hetzner. Anyone can look up the server's address at Hetzner from now on, and the proxy no longer protects it. Undo cancels the move while public DNS still points at Cloudflare, but the address stays known`,
              [ONE_DOMAIN, "Hetzner"],
            ),
          )(route);
        // action is field 2 (tag 0x10): START=1, CANCEL=2, FINISH=3
        if (post?.includes(Buffer.from([0x10, 0x02]))) {
          pendingAction = "cancel";
          pendingChange = {
            id: "chg_move_cancel",
            summary: `Cancel moving ${FLEET_DOMAIN} DNS to Hetzner`,
            reason: "dns_move_cancel",
            message: `Removes Dockwell's records for ${FLEET_DOMAIN} at Hetzner and keeps Cloudflare serving.`,
            names: [FLEET_DOMAIN, "Cloudflare", "Hetzner"],
          };
        } else if (post?.includes(Buffer.from([0x10, 0x03]))) {
          pendingAction = "finish";
          pendingChange = {
            id: "chg_move_finish",
            summary: `Finish moving ${FLEET_DOMAIN} DNS to Hetzner`,
            reason: "dns_move_finish",
            message: `Switches ${FLEET_DOMAIN} to Hetzner and removes Dockwell's old records at Cloudflare.`,
            names: [FLEET_DOMAIN, "Cloudflare", "Hetzner"],
          };
        } else {
          pendingAction = "start";
          pendingChange = {
            id: "chg_move_start",
            summary: `Start moving ${FLEET_DOMAIN} DNS from Cloudflare to Hetzner`,
            reason: "dns_move_start",
            message: `Writes matching records for ${FLEET_DOMAIN} at Hetzner while keeping Cloudflare live.`,
            names: [FLEET_DOMAIN, "Cloudflare", "Hetzner", "example.com", ...HZ_NS],
          };
        }
        pendingApplied = false;
        return answer(
          encodePlanChange(
            pendingChange.id,
            fixture.envId,
            pendingChange.summary,
            false,
            pendingChange.reason,
            pendingChange.message,
            pendingChange.names,
          ),
        )(route);
      });
      await page.route(applyChangeRe, (route) => {
        pendingApplied = true;
        if (pendingAction === "join") batchUnjoined = false;
        else if (pendingAction === "cloud_start") cloudEntryMoving = true;
        else if (pendingAction === "fip_start") floatingEntryMoving = true;
        else if (pendingAction === "start") fixture.stage = "dual_published";
        else if (pendingAction === "cancel") fixture.stage = "cloudflare";
        else if (pendingAction === "finish") fixture.stage = "hetzner";
        return answer(
          encodePlanChange(
            pendingChange.id,
            fixture.envId,
            pendingChange.summary,
            true,
            pendingChange.reason,
            pendingChange.message,
            pendingChange.names,
          ),
        )(route);
      });
      await page.route(watchChangeRe, (route) => {
        const payload = encodePlanChange(
          pendingChange.id,
          fixture.envId,
          pendingChange.summary,
          pendingApplied,
          pendingChange.reason,
          pendingChange.message,
          pendingChange.names,
        );
        return route.fulfill({
          contentType: "application/connect+proto",
          body: Buffer.concat([frame(payload), frame(Buffer.from("{}"), 2)]),
        });
      });

      try {
        await page.goto(`${origin}/domains`);
        const row = page.getByRole("row", { name: new RegExp(FLEET_DOMAIN) });
        await row.getByRole("button", { name: "Traffic path" }).waitFor({ timeout: SEEN_WITHIN });
        await row.getByRole("button", { name: "Traffic path" }).click();

        const sheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        const dns = sheet.getByRole("listitem", { name: "DNS" });
        await dns.getByText("Cloudflare, zone example.com").waitFor({ timeout: SEEN_WITHIN });

        step("DNS move: Traffic path excludes RFC 2136 from the destinations");
        await dns.getByRole("button", { name: "Move to Hetzner DNS" }).waitFor({ timeout: SEEN_WITHIN });
        if (!guardedCandidate || (await dns.getByText(/RFC 2136/).count()))
          fail("guarded move destination was offered or the fixture was missed");
        // Start move from Cloudflare to Hetzner DNS.
        await dns.getByRole("button", { name: "Move to Hetzner DNS" }).click();
        const startPlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        await startPlan
          .getByText(/Writes matching records for move-fleet\.example\.com at Hetzner/)
          .waitFor({ timeout: 15_000 });
        await applyTopPlan();

        // Dual-published: separate current & new provider rows, phase badge, copyable nameservers.
        await dns.getByText("Moving to Hetzner · waiting for delegation").waitFor({ timeout: SEEN_WITHIN });
        await dns.getByText("Renews through Cloudflare · public DNS still points at Cloudflare").waitFor();
        await dns.getByText("Current · Cloudflare, zone example.com").waitFor();
        await dns.getByText("New · Hetzner, zone example.com").waitFor();
        if ((await dns.getByText("A 203.0.113.10").count()) !== 2) {
          fail("Traffic path did not render separate current and new provider rows for A 203.0.113.10");
        }
        await dns.getByText("Set these nameservers at your registrar").waitFor();
        await dns.getByText("helium.ns.hetzner.de").waitFor();
        await dns.getByRole("button", { name: "Copy nameservers" }).waitFor();
        await shoot(page, "dns-move-dual-published");

        // Phone viewport (390x844): zero overflow and 44 px touch targets on move buttons.
        step("DNS move: verify Traffic path move layout and touch targets on a 390 px phone");
        await atWidth(page, { width: 390, height: 844 });
        await fitsPhone(page, "Traffic path during DNS move");
        const small = (await checkTouchTargets(page)).filter((found) =>
          /traffic-actions|traffic-dns-move/.test(found.detail),
        );
        if (small.length > 0) {
          fail(`DNS move buttons below 44 px on phone: ${small.map((f) => f.detail).join("; ")}`);
        }
        await shoot(page, "dns-move-phone");
        await atWidth(page, { width: 1440, height: 900 });

        // A day of waiting on the registrar: the alert says so, with what resumes or cancels the move.
        step("DNS move: a stalled move's alert resumes or cancels it, and opens its Traffic path");
        await page.route(listAlertsRe, (route) => answer(encodeStalledMoveAlert())(route));
        await page.goto(`${origin}/alerts`);
        const card = page.getByRole("region", { name: "Open" }).getByRole("article").filter({ hasText: FLEET_DOMAIN });
        await card
          .getByText(`${FLEET_DOMAIN} waits for its nameservers to point at Hetzner`)
          .waitFor({ timeout: SEEN_WITHIN });
        await card
          .getByText("Every record is ready at Hetzner, and the registrar still points at the old provider.")
          .waitFor();
        await card.getByRole("button", { name: "Copy nameservers" }).waitFor({ timeout: SEEN_WITHIN });
        await card.getByRole("button", { name: "Cancel move" }).waitFor();
        if ((await card.getByRole("button", { name: "Finish move" }).count()) > 0) {
          fail("A move that waits on its registrar offered Finish move");
        }
        await shoot(page, "dns-move-stalled-alert");
        await atWidth(page, { width: 390, height: 844 });
        await fitsPhone(page, "a stalled DNS move's alert");
        const smallAlert = (await checkTouchTargets(page)).filter((found) => /alerts-actions/.test(found.detail));
        if (smallAlert.length > 0) {
          fail(`Alert buttons below 44 px on phone: ${smallAlert.map((f) => f.detail).join("; ")}`);
        }
        await atWidth(page, { width: 1440, height: 900 });
        await card.getByRole("link", { name: "Open Traffic path" }).click();
        await page.waitForURL((url) => url.pathname === "/domains" && url.searchParams.get("traffic") === FLEET_DOMAIN);
        await dns.getByText("Moving to Hetzner · waiting for delegation").waitFor({ timeout: SEEN_WITHIN });
        await page.unroute(listAlertsRe);

        // Cancel move while waiting for delegation (inside the standalone More menu) -> returns to Cloudflare alone.
        step("DNS move: cancel move while waiting for delegation, then re-start and finish");
        await dns.getByRole("button", { name: `More actions for ${FLEET_DOMAIN} move` }).click();
        await page.getByRole("menuitem", { name: "Release DNS management" }).waitFor();
        await page.getByRole("menuitem", { name: "Cancel move" }).click();
        const cancelPlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        await cancelPlan
          .getByText(/Removes Dockwell's records for move-fleet\.example\.com at Hetzner/)
          .waitFor({ timeout: 15_000 });
        await applyTopPlan();
        await dns.getByText("Cloudflare, zone example.com").waitFor({ timeout: SEEN_WITHIN });
        await dns.getByRole("button", { name: "Move to Hetzner DNS" }).waitFor();

        // Re-start move and walk Check again through split -> delegated -> quiet_wait -> verified.
        await dns.getByRole("button", { name: "Move to Hetzner DNS" }).click();
        await onTop(page.getByRole("dialog", { name: "Review plan" })).waitFor({ timeout: 15_000 });
        await applyTopPlan();
        await dns.getByText("Moving to Hetzner · waiting for delegation").waitFor({ timeout: SEEN_WITHIN });

        await dns.getByRole("button", { name: "Check again" }).click();
        await dns.getByText("Moving to Hetzner · delegation updating").waitFor({ timeout: SEEN_WITHIN });
        await dns.getByText("Renews through Cloudflare · public DNS doesn't agree on Hetzner yet").waitFor();
        await dns.getByRole("button", { name: `More actions for ${FLEET_DOMAIN} move` }).click();
        if ((await page.getByRole("menuitem", { name: "Cancel move" }).count()) > 0) {
          fail("Cancel move was still shown during split delegation");
        }
        await page.keyboard.press("Escape");

        await dns.getByRole("button", { name: "Check again" }).click();
        await dns.getByText("Moving to Hetzner · waiting for answers").waitFor({ timeout: SEEN_WITHIN });
        await dns.getByText("Renews through Hetzner · public DNS points at Hetzner").waitFor();
        await dns
          .getByText(/oxygen\.ns\.hetzner\.com/)
          .first()
          .waitFor();
        await dns.getByText("oxygen.ns.hetzner.com doesn't answer with edge-2's address 198.51.100.20").waitFor();
        await dns.getByRole("button", { name: `More actions for ${FLEET_DOMAIN} move` }).click();
        if ((await page.getByRole("menuitem", { name: "Cancel move" }).count()) > 0) {
          fail("Cancel move was still shown after delegation moved to Hetzner");
        }
        await page.keyboard.press("Escape");

        await dns.getByRole("button", { name: "Check again" }).click();
        await dns.getByText(/Ready to switch in 1 d 4 h ·/).waitFor({ timeout: SEEN_WITHIN });
        await dns.getByText("Renews through Hetzner · public DNS points at Hetzner").waitFor();
        if ((await dns.getByRole("button", { name: "Finish move" }).count()) > 0) {
          fail("Finish move was shown during the quiet-wait period");
        }

        await dns.getByRole("button", { name: "Check again" }).click();
        await dns.getByText("Ready to switch to Hetzner").waitFor({ timeout: SEEN_WITHIN });
        await dns.getByRole("button", { name: "Finish move" }).waitFor();
        await shoot(page, "dns-move-verified");

        // Close sheet briefly to check the Domains list summary says Ready to switch to Hetzner.
        await sheet.getByRole("button", { name: "Close" }).click();
        await page.reload();
        const rowVerified = page.getByRole("row", { name: new RegExp(FLEET_DOMAIN) });
        await rowVerified.getByText("Ready to switch to Hetzner").waitFor({ timeout: SEEN_WITHIN });
        await rowVerified.getByRole("button", { name: "Traffic path" }).click();

        // Finish move -> switches cleanly to Hetzner alone!
        const sheetAgain = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        const dnsAgain = sheetAgain.getByRole("listitem", { name: "DNS" });
        await dnsAgain.getByRole("button", { name: "Finish move" }).click();
        const finishPlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        await finishPlan.getByText(/Switches move-fleet\.example\.com to Hetzner/).waitFor({ timeout: 15_000 });
        await applyTopPlan();

        await dnsAgain.getByText("Hetzner, zone example.com").waitFor({ timeout: SEEN_WITHIN });
        if ((await dnsAgain.getByText("Current ·").count()) > 0) {
          fail("Traffic path still showed move rows after Finish move");
        }
        await shoot(page, "dns-move-finished");
        await sheetAgain.getByRole("button", { name: "Close" }).click();

        // A domain served from one server opens Traffic path from its row, and its move says it
        // leaves Cloudflare's proxy before anything is written (ADR 0138, section 8, part b).
        step("DNS move: a single-server domain opens Traffic path and says it leaves Cloudflare's proxy");
        const oneRow = page.getByRole("row", { name: new RegExp(ONE_DOMAIN.replaceAll(".", "\\.")) });
        await oneRow
          .getByRole("button", { name: new RegExp(`Actions for ${ONE_DOMAIN.replaceAll(".", "\\.")}`) })
          .click();
        await page.getByRole("menuitem", { name: "Traffic path" }).click();
        const oneSheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        await oneSheet.getByText(/Served from /).waitFor({ timeout: 15_000 });
        if ((await oneSheet.getByText("Each server sends to its own replicas").count()) > 0) {
          fail("Traffic path showed the fleet mesh callout for a domain served from one server");
        }
        const oneDns = oneSheet.getByRole("listitem", { name: "DNS" });
        await oneDns.getByRole("button", { name: "Move to Hetzner DNS" }).click({ timeout: SEEN_WITHIN });
        const onePlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        await onePlan
          .getByText(`${ONE_DOMAIN} leaves Cloudflare's proxy for DNS-only records at Hetzner`)
          .waitFor({ timeout: 15_000 });
        await shoot(page, "dns-move-one-server-unproxy");
        if ((await oneSheet.getByRole("button", { name: "Choose Hetzner entry" }).count()) > 0) {
          fail("Traffic path offered a Hetzner entry for a domain served from one server");
        }
        await onePlan.getByRole("button", { name: "Cancel" }).click();
        await oneSheet.getByRole("button", { name: "Close" }).click();

        // Part 4 (ADR 0138, section 8, part c + Z1): a domain added mid-batch
        // holds Copy nameservers until it joins; once it joins, Domains and
        // Traffic path show members and one set of copyable nameservers at
        // 1440 px and 390 px with 44 px phone touch targets.
        step(
          "DNS move: unjoined domain added mid-batch holds Copy nameservers until it joins, then shows batch cleanly on desktop and phone",
        );
        batchMode = true;
        batchUnjoined = true;
        await page.reload();
        const batchCard = page.locator(".domains-move-batch");
        await batchCard
          .getByRole("heading", { name: "Moving example.com to Hetzner" })
          .waitFor({ timeout: SEEN_WITHIN });
        await batchCard.getByText("Waiting for 1 domain to join").waitFor({ timeout: SEEN_WITHIN });
        await batchCard.getByRole("button", { name: FLEET_DOMAIN }).waitFor();
        await batchCard.getByRole("button", { name: ONE_DOMAIN }).waitFor();
        // Z1: Copy nameservers MUST be withheld while blog.example.com is unjoined.
        await batchCard
          .getByText(`Add ${LATE_DOMAIN} to this move before switching example.com's nameservers.`)
          .waitFor({ timeout: SEEN_WITHIN });
        if ((await page.getByRole("button", { name: "Copy nameservers" }).count()) !== 0) {
          fail("Domains page offered Copy nameservers while an unjoined domain remained in the zone (Z1)");
        }
        await shoot(page, "dns-move-zone-batch-held");
        await batchCard.getByRole("button", { name: "Add 1 domain to move" }).click();
        await onTop(page.getByRole("dialog", { name: "Review plan" })).waitFor({ timeout: 15_000 });
        await applyTopPlan();

        // Once blog.example.com joins, all 3 members + *.example.com wildcard cert appear and Copy nameservers is offered once!
        await batchCard.getByRole("button", { name: LATE_DOMAIN }).waitFor({ timeout: SEEN_WITHIN });
        await batchCard.getByText("Waiting for delegation").waitFor({ timeout: SEEN_WITHIN });
        await batchCard.getByText("*.example.com").waitFor({ timeout: SEEN_WITHIN });
        await batchCard
          .getByText("Renews through Cloudflare · public DNS still points at Cloudflare")
          .waitFor({ timeout: SEEN_WITHIN });
        await batchCard.getByRole("button", { name: "Copy nameservers" }).waitFor({ timeout: SEEN_WITHIN });
        if ((await page.getByRole("button", { name: "Copy nameservers" }).count()) !== 1) {
          fail("Domains page did not show Copy nameservers exactly once after unjoined domain joined");
        }
        await plan.waitFor({ state: "detached" }).catch(() => {});
        await page.waitForTimeout(300);
        await shoot(page, "dns-move-zone-batch-domains");
        // Z4: Domains card offers zone-wide release and Cancel move inside its More menu.
        await batchCard.getByRole("button", { name: "More actions for example.com move" }).click();
        await page.getByRole("menuitem", { name: "Cancel move" }).waitFor();
        await page.getByRole("menuitem", { name: "Release DNS management for example.com" }).waitFor();
        await page.keyboard.press("Escape");

        // Phone check on Domains page with active zone move batch card.
        await atWidth(page, { width: 390, height: 844 });
        await fitsPhone(page, "Domains page during zone move batch");
        const smallBatchDomains = (await checkTouchTargets(page)).filter((found) =>
          /zone-batch|domains-move-batch/.test(found.detail),
        );
        if (smallBatchDomains.length > 0) {
          fail(`Zone batch controls below 44 px on phone: ${smallBatchDomains.map((f) => f.detail).join("; ")}`);
        }
        await atWidth(page, { width: 1440, height: 900 });

        // Open Traffic path on fleet member from the batch panel, then switch in-place to the single-server member.
        await batchCard.getByRole("button", { name: FLEET_DOMAIN }).click();
        const batchSheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        const batchDns = batchSheet.getByRole("listitem", { name: "DNS" });
        await batchDns.getByText("Zone move · example.com to Hetzner · 3 domains").waitFor({ timeout: SEEN_WITHIN });
        await batchDns.getByText("Waiting for delegation").waitFor({ timeout: SEEN_WITHIN });
        await batchDns.getByText("*.example.com").waitFor({ timeout: SEEN_WITHIN });
        if (
          (await batchDns.getByText("Renews through Cloudflare · public DNS still points at Cloudflare").count()) !== 1
        ) {
          fail("Traffic path should show the shared wildcard renewal line exactly once inside the zone batch");
        }
        if ((await batchDns.getByRole("button", { name: "Copy nameservers" }).count()) !== 1) {
          fail("Traffic path did not show Copy nameservers once for the zone move batch");
        }
        // Z4: Traffic path offers Release for the inspected member only inside its More menu.
        await batchDns.getByRole("button", { name: "More actions for example.com move" }).click();
        await page.getByRole("menuitem", { name: `Release DNS management for ${FLEET_DOMAIN}` }).waitFor();
        await page.keyboard.press("Escape");
        await batchDns.getByRole("button", { name: ONE_DOMAIN }).click();
        await batchSheet.getByText(/Served from /).waitFor({ timeout: SEEN_WITHIN });
        await page.waitForTimeout(300);
        await shoot(page, "dns-move-zone-batch-traffic");
        await batchDns.getByRole("button", { name: "More actions for example.com move" }).click();
        await page.getByRole("menuitem", { name: `Release DNS management for ${ONE_DOMAIN}` }).waitFor();
        await page.keyboard.press("Escape");

        // Phone check on Traffic path during active zone move batch.
        await atWidth(page, { width: 390, height: 844 });
        await fitsPhone(page, "Traffic path during zone move batch");
        const smallBatchSheet = (await checkTouchTargets(page)).filter((found) =>
          /zone-batch|traffic-actions|traffic-dns-move/.test(found.detail),
        );
        if (smallBatchSheet.length > 0) {
          fail(
            `Traffic path zone batch buttons below 44 px on phone: ${smallBatchSheet.map((f) => f.detail).join("; ")}`,
          );
        }
        await atWidth(page, { width: 1440, height: 900 });
        await batchSheet.getByRole("button", { name: "Close" }).click();

        // Part 4b (ADR 0138, section 8, part d2): after delegation agrees on Hetzner
        // mid-quiet-period, both Domains and Traffic path show *.example.com renewing
        // through Hetzner with balanced desktop and 390 px phone layout.
        step("DNS move: shared wildcard certificate hands off to Hetzner in Domains and Traffic path (part d2)");
        batchHandedOff = true;
        await page.reload();
        await batchCard.getByText("*.example.com").waitFor({ timeout: SEEN_WITHIN });
        await batchCard
          .getByText("Renews through Hetzner · public DNS points at Hetzner")
          .waitFor({ timeout: SEEN_WITHIN });
        await page.waitForTimeout(300);
        await shoot(page, "dns-move-wildcard-handed-off-domains");
        await atWidth(page, { width: 390, height: 844 });
        await fitsPhone(page, "Domains page during handed-off wildcard zone batch");
        await atWidth(page, { width: 1440, height: 900 });

        await batchCard.getByRole("button", { name: FLEET_DOMAIN }).click();
        const wildSheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        const wildDns = wildSheet.getByRole("listitem", { name: "DNS" });
        await wildDns.getByText("*.example.com").waitFor({ timeout: SEEN_WITHIN });
        if ((await wildDns.getByText("Renews through Hetzner · public DNS points at Hetzner").count()) !== 1) {
          fail("Traffic path should show handed-off shared wildcard renewal line exactly once");
        }
        await page.waitForTimeout(300);
        await shoot(page, "dns-move-wildcard-handed-off-traffic");
        await atWidth(page, { width: 390, height: 844 });
        await fitsPhone(page, "Traffic path during handed-off wildcard zone batch");
        await atWidth(page, { width: 1440, height: 900 });
        await wildSheet.getByRole("button", { name: "Close" }).click();
        batchHandedOff = false;
        batchMode = false;

        // Part 5 (ADR 0138, section 8, part e): a fleet domain behind a ready
        // Hetzner Cloud load balancer starts moving from Traffic path and shows
        // live entry records on both providers at 1440 px and 390 px.
        step("DNS move: ready Hetzner Cloud load balancer domain moves through Traffic path on desktop and phone");
        await page.reload();
        const lbRow = page.getByRole("row", { name: new RegExp(CLOUD_ENTRY_DOMAIN.replaceAll(".", "\\.")) });
        await lbRow.getByRole("button", { name: "Traffic path" }).waitFor({ timeout: SEEN_WITHIN });
        await lbRow.getByRole("button", { name: "Traffic path" }).click();

        const lbSheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        const lbDns = lbSheet.getByRole("listitem", { name: "DNS" });
        await lbDns.getByText("Hetzner load balancer · fsn1 · web").waitFor({ timeout: SEEN_WITHIN });
        await lbDns.getByText("Cloudflare, zone example.com").waitFor();
        await lbDns.getByText("198.51.100.50").waitFor();
        await lbDns.getByText("2001:db8::50").waitFor();
        await lbDns.getByRole("button", { name: "Move to Hetzner DNS" }).waitFor();
        await page.waitForTimeout(300);
        await shoot(page, "dns-move-cloud-entry-ready");

        await lbDns.getByRole("button", { name: "Move to Hetzner DNS" }).click();
        const lbStartPlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        await lbStartPlan
          .getByText(/Writes matching records for move-lb\.example\.com at Hetzner/)
          .waitFor({ timeout: 15_000 });
        await applyTopPlan();

        await lbDns.getByText("Hetzner load balancer · fsn1 · web").waitFor({ timeout: SEEN_WITHIN });
        await lbDns.getByText("Moving to Hetzner · waiting for delegation").waitFor();
        await lbDns.getByText("Renews through Cloudflare · public DNS still points at Cloudflare").waitFor();
        await lbDns.getByText("Current · Cloudflare, zone example.com").waitFor();
        await lbDns.getByText("New · Hetzner, zone example.com").waitFor();
        if ((await lbDns.getByText("A 198.51.100.50").count()) !== 2) {
          fail("Traffic path did not render Current and New provider rows for A 198.51.100.50");
        }
        if ((await lbDns.getByText("AAAA 2001:db8::50").count()) !== 2) {
          fail("Traffic path did not render Current and New provider rows for AAAA 2001:db8::50");
        }
        if ((await lbDns.getByText("Unhealthy").count()) !== 0) {
          fail("Traffic path showed withdrawn direct fallback rows as Unhealthy during cloud-entry DNS move");
        }
        await lbDns.getByRole("button", { name: "Copy nameservers" }).waitFor();
        await plan.waitFor({ state: "detached" }).catch(() => {});
        await page.waitForTimeout(300);
        await shoot(page, "dns-move-cloud-entry-moving");

        await atWidth(page, { width: 390, height: 844 });
        await fitsPhone(page, "Traffic path during Hetzner entry DNS move");
        const smallCloudSheet = (await checkTouchTargets(page)).filter((found) =>
          /traffic-actions|traffic-dns-move/.test(found.detail),
        );
        if (smallCloudSheet.length > 0) {
          fail(`Cloud entry move buttons below 44 px on phone: ${smallCloudSheet.map((f) => f.detail).join("; ")}`);
        }
        await atWidth(page, { width: 1440, height: 900 });
        await lbSheet.getByRole("button", { name: "Close" }).click();

        // Part 5b (E7): ready Hetzner Floating IPv4 + direct IPv6 moves through
        // Traffic path showing the floating IPv4 entry record beside direct server AAAA.
        step(
          "DNS move: ready Hetzner floating IPv4 + direct IPv6 domain moves through Traffic path on desktop and phone",
        );
        const fipRow = page.getByRole("row", { name: new RegExp(FLOATING_ENTRY_DOMAIN.replaceAll(".", "\\.")) });
        await fipRow.getByRole("button", { name: "Traffic path" }).waitFor({ timeout: SEEN_WITHIN });
        await fipRow.getByRole("button", { name: "Traffic path" }).click();

        const fipSheet = onTop(page.getByRole("dialog", { name: "Traffic path" }));
        const fipDns = fipSheet.getByRole("listitem", { name: "DNS" });
        await fipDns.getByText("Hetzner floating IP · fsn1 · web").waitFor({ timeout: SEEN_WITHIN });
        await fipDns.getByText("Cloudflare, zone example.com").waitFor();
        await fipDns.getByText("198.51.100.51").waitFor();
        await fipDns.getByText("2001:db8::10").waitFor();
        await fipDns.getByRole("button", { name: "Move to Hetzner DNS" }).waitFor();
        await page.waitForTimeout(300);
        await shoot(page, "dns-move-cloud-entry-fip-ready");

        await fipDns.getByRole("button", { name: "Move to Hetzner DNS" }).click();
        const fipStartPlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        await fipStartPlan
          .getByText(/Writes matching records for move-fip\.example\.com at Hetzner/)
          .waitFor({ timeout: 15_000 });
        await applyTopPlan();

        await fipDns.getByText("Hetzner floating IP · fsn1 · web").waitFor({ timeout: SEEN_WITHIN });
        await fipDns.getByText("Moving to Hetzner · waiting for delegation").waitFor();
        await fipDns.getByText("Current · Cloudflare, zone example.com").waitFor();
        await fipDns.getByText("New · Hetzner, zone example.com").waitFor();
        if ((await fipDns.getByText("A 198.51.100.51").count()) !== 2) {
          fail("Traffic path did not render Current and New provider rows for A 198.51.100.51");
        }
        if ((await fipDns.getByText("AAAA 2001:db8::10").count()) !== 2) {
          fail("Traffic path did not render Current and New provider rows for direct AAAA 2001:db8::10");
        }
        if ((await fipDns.getByText("Hetzner floating IP", { exact: true }).count()) !== 2) {
          fail("Traffic path did not label floating IPv4 records as Hetzner floating IP");
        }
        if ((await fipDns.getByText("edge-2", { exact: true }).count()) !== 2) {
          fail("Traffic path did not attribute direct AAAA records to edge-2 during floating IP move");
        }
        if ((await fipDns.getByText("Unhealthy").count()) !== 0) {
          fail("Traffic path showed withdrawn direct fallback rows as Unhealthy during floating IP move");
        }
        await fipDns.getByRole("button", { name: "Copy nameservers" }).waitFor();
        await plan.waitFor({ state: "detached" }).catch(() => {});
        await page.waitForTimeout(300);
        await shoot(page, "dns-move-cloud-entry-fip-moving");

        await atWidth(page, { width: 390, height: 844 });
        await fitsPhone(page, "Traffic path during Hetzner floating IP DNS move");
        const smallFipSheet = (await checkTouchTargets(page)).filter((found) =>
          /traffic-actions|traffic-dns-move/.test(found.detail),
        );
        if (smallFipSheet.length > 0) {
          fail(`Floating IP move buttons below 44 px on phone: ${smallFipSheet.map((f) => f.detail).join("; ")}`);
        }
        await atWidth(page, { width: 1440, height: 900 });
        await fipSheet.getByRole("button", { name: "Close" }).click();
      } finally {
        await page.unroute(watchRe);
        await page.unroute(listDomainsRe);
        await page.unroute(listTrafficRe);
        await page.unroute(getTrafficRe);
        await page.unroute(providersRe);
        await page.unroute(planMoveRe);
        await page.unroute(applyChangeRe);
        await page.unroute(watchChangeRe);
        await page.unroute(listAlertsRe);
        await atWidth(page, { width: 1440, height: 900 });
      }

      // Part 1b: After the 15 s interactive negative cache (D20) expires,
      // public delegation agreed on Hetzner picks Hetzner automatically.
      step("DNS move: public delegation picks Hetzner automatically without asking");
      if (projectId) {
        const deadline = Date.now() + 20_000;
        let last: string | undefined;
        while (Date.now() < deadline) {
          const provRes = (await (
            await page.request.get(
              `${origin}/v1/dnsProviders?project_id=${encodeURIComponent(projectId)}&domain=del-auto.example.com`,
            )
          ).json()) as { delegatedProvider?: string };
          last = provRes.delegatedProvider;
          if (last === "hetzner") break;
          await new Promise((resolve) => setTimeout(resolve, 1000));
        }
        if (last !== "hetzner") {
          fail(`ListDnsProviders(domain) returned delegatedProvider=${JSON.stringify(last)}, want "hetzner"`);
        }
      }
      await page.goto(`${origin}/websites`);
      await page.getByRole("link", { name: "New website" }).click();
      const autoSheet = page.getByRole("dialog", { name: "New website" });
      await autoSheet.waitFor();
      await autoSheet.getByRole("textbox", { name: "Subdomain" }).fill("del-auto");
      await autoSheet.getByText("Free in Dockwell and at Hetzner").waitFor({ timeout: 30_000 });
      if ((await autoSheet.getByText(/More than one DNS provider holds/).count()) > 0) {
        fail("New website asked to choose a provider even though public delegation agreed on Hetzner");
      }
      await shoot(page, "dns-move-delegation-autopick");

      await autoSheet.getByRole("button", { name: /Review plan|Create website/ }).click();
      const autoPlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
      await autoPlan.waitFor({ timeout: 30_000 });
      await autoPlan
        .getByRole("region", { name: "At Hetzner" })
        .getByText("Write the DNS record for del-auto.example.com at Hetzner")
        .waitFor({ timeout: 15_000 });
      await autoPlan.getByRole("button", { name: /Cancel/ }).click();
      await autoSheet.waitFor();
      await autoSheet.getByRole("button", { name: "Cancel" }).click();
    } finally {
      await resetDelegation();
      cli("servers", "set-public-address", server.id, "--address", "", "--yes");

      if (seededHz || seededCf) {
        step("DNS move: clean up seeded DNS providers");
        await page.goto(`${origin}/settings/integrations`);
        const dnsRegion = page.getByRole("region", { name: "DNS and proxies" });
        await dnsRegion.waitFor({ timeout: 20_000 });
        if (seededHz) {
          const hzCard = dnsRegion.getByRole("article", { name: "Hetzner DNS" });
          await hzCard.getByRole("button", { name: "Manage" }).click();
          const manage = page.getByRole("dialog", { name: "DNS provider hetzner" });
          await manage.getByRole("button", { name: "Remove" }).click();
          const confirm = plan.getByRole("button", { name: /Delete hetzner|Apply plan/ });
          await confirm.waitFor({ timeout: 15_000 });
          await confirm.click();
          await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
          await plan.getByRole("button", { name: "Done" }).click();
        }
        if (seededCf) {
          const cfCardAgain = dnsRegion.getByRole("article", { name: "Cloudflare" });
          await cfCardAgain.getByRole("button", { name: "Manage" }).click();
          const manage = page.getByRole("dialog", { name: "DNS provider cloudflare" });
          await manage.getByRole("button", { name: "Remove" }).click();
          const confirm = plan.getByRole("button", { name: /Delete cloudflare|Apply plan/ });
          await confirm.waitFor({ timeout: 15_000 });
          await confirm.click();
          await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
          await plan.getByRole("button", { name: "Done" }).click();
        }
      }
    }
  },
};
