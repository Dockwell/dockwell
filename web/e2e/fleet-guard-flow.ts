// SPDX-License-Identifier: AGPL-3.0-only

// The fleet guard (ADR 0147). A drain the guard refuses is still planned, and offers
// only Stop serving anyway, with the outage it states and the plan's code typed. The
// fake Docker Engine runs no ingress, no record keeper and no DNS provider, so the
// drain is planned for real, of the control server, from the CLI, and the plan the
// browser reads is marked as the guard marks a refused one: fleet_outage, and its
// notes. Apply carries the code; its answer is held back, so nothing is cordoned.
// Desktop, then a phone in zh-CN.
import { execFileSync } from "node:child_process";

import type { Page, Route } from "playwright-core";

import type { Flow, FlowRun } from "./flows.ts";
import { checkPhoneZh, setLocale } from "./phone-zh.ts";
import { atWidth } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

const DOMAIN = "app.example.com";

const readVarint = (buf: Buffer, at: number): [number, number] => {
  let n = 0;
  let shift = 1;
  for (;;) {
    const b = buf[at++] ?? 0;
    n += (b & 127) * shift;
    shift *= 128;
    if (b < 128) return [n, at];
  }
};

/** A message's fields, in order, each whole as written and, for a length-delimited one, its body. */
function fields(buf: Buffer): { field: number; whole: Buffer; body?: Buffer }[] {
  const out: { field: number; whole: Buffer; body?: Buffer }[] = [];
  let at = 0;
  while (at < buf.length) {
    const start = at;
    let tag: number;
    [tag, at] = readVarint(buf, at);
    const kind = tag & 7;
    let body: Buffer | undefined;
    if (kind === 2) {
      let len: number;
      [len, at] = readVarint(buf, at);
      body = buf.subarray(at, at + len);
      at += len;
    } else if (kind === 0) [, at] = readVarint(buf, at);
    else if (kind === 1) at += 8;
    else if (kind === 5) at += 4;
    out.push({ field: Math.floor(tag / 8), whole: buf.subarray(start, at), body });
  }
  return out;
}

/** buf with what follows added to the message at path, a field number at each level. */
function appendAt(buf: Buffer, path: number[], more: Buffer): Buffer {
  if (path.length === 0) return Buffer.concat([buf, more]);
  const [head, ...rest] = path;
  return Buffer.concat(
    fields(buf).map((f) => (f.field === head && f.body ? bytes(f.field, appendAt(f.body, rest, more)) : f.whole)),
  );
}

/** A string field of a request, by number. */
function stringField(buf: Buffer, field: number): string {
  return (
    fields(buf)
      .find((f) => f.field === field)
      ?.body?.toString("utf8") ?? ""
  );
}

/** What the guard adds to a refused plan: fleet_outage (820) and its notes (8). */
const refusal = Buffer.concat([
  number(820, 1),
  bytes(
    8,
    Buffer.concat([
      bytes(1, "fleet_outage"),
      bytes(
        2,
        `Dockwell can't check IPv6 from the control server, and no other server could look, so no server is shown to serve ${DOMAIN} over IPv6.`,
      ),
      bytes(4, DOMAIN),
      bytes(4, "IPv6"),
      bytes(4, "ipv6_unchecked"),
    ]),
  ),
  bytes(8, Buffer.concat([bytes(1, "fleet_cache_window"), bytes(4, DOMAIN), bytes(4, "web-2"), bytes(4, "60")])),
]);

const frame = (b: Buffer, flag = 0) => {
  const head = Buffer.alloc(5);
  head[0] = flag;
  head.writeUInt32BE(b.length, 1);
  return Buffer.concat([head, b]);
};

async function refusedDrain(page: Page, run: FlowRun): Promise<void> {
  const { origin, step, shoot, bin, data, env } = run;
  const cli = (...args: string[]) =>
    execFileSync(bin, [...args, "--data-dir", data, "--log-format", "json"], {
      encoding: "utf8",
      env: { ...process.env, ...env, USER: "mira", DOCKWELL_URL: "", DOCKWELL_TOKEN: "" },
    });
  cli("login", "--local");
  const servers = JSON.parse(cli("servers", "list", "--json")) as { servers?: { id: string; name: string }[] };
  const control = servers.servers?.[0];
  if (!control) throw new Error("fleet guard: no server to plan a drain of");
  const planned = JSON.parse(cli("servers", "drain", "--server-ids", control.id, "--plan-only", "--json")) as {
    change?: { id: string; plan?: { fingerprint?: string } };
  };
  const id = planned.change?.id ?? "";
  const code = (planned.change?.plan?.fingerprint ?? "").slice(0, 8);
  if (!id || !code) throw new Error(`fleet guard: the drain wasn't planned: ${JSON.stringify(planned)}`);

  let change: Buffer = Buffer.alloc(0);
  const applied: string[] = [];
  const getChange = /\/dockwell\.v1\.ChangeService\/GetChange(\?|$)/;
  const watchChange = /\/dockwell\.v1\.ChangeService\/WatchChange(\?|$)/;
  const applyChange = /\/dockwell\.v1\.ChangeService\/ApplyChange(\?|$)/;
  await page.route(getChange, async (route: Route) => {
    // A reload, as switching the locale does, can abort a read on its way: it's let go.
    try {
      const real = await route.fetch();
      const body = await real.body();
      // GetChangeResponse.change (1) . Change.plan (7)
      const reserved = bytes(
        8,
        Buffer.concat([
          bytes(1, "fleet_outage"),
          bytes(2, "No other server can take the reserved IP at DigitalOcean."),
          bytes(4, DOMAIN),
          bytes(4, "IPv4"),
          bytes(4, "entry_busy"),
        ]),
      );
      const marked = appendAt(body, [1, 7], Buffer.concat([refusal, reserved]));
      change = fields(marked).find((f) => f.field === 1)?.body ?? Buffer.alloc(0);
      await route.fulfill({ status: 200, contentType: "application/proto", body: marked });
    } catch {
      await route.abort().catch(() => {});
    }
  });
  await page.route(watchChange, (route: Route) =>
    route
      .fulfill({
        status: 200,
        contentType: "application/connect+proto",
        body: Buffer.concat([frame(bytes(1, change)), frame(Buffer.from("{}"), 2)]),
      })
      .catch(() => {}),
  );
  await page.route(applyChange, (route: Route) => {
    // ApplyChangeRequest.accept_fleet_outage (820)
    applied.push(stringField(route.request().postDataBuffer() ?? Buffer.alloc(0), 820));
    return route.fulfill({
      status: 412,
      contentType: "application/json",
      body: JSON.stringify({ code: "failed_precondition", message: "held back by the e2e flow" }),
    });
  });

  const open = async () => {
    await page.goto(`${origin}/changes/${id}`);
    const sheet = page.getByRole("dialog", { name: /Review plan|审查计划/ });
    await sheet.waitFor();
    return sheet;
  };
  try {
    step("fleet guard: a refused drain offers only Stop serving anyway, with its outage and code");
    await atWidth(page, { width: 1440, height: 900 });
    let sheet = await open();
    await sheet
      .getByRole("alert")
      .filter({ hasText: `This leaves ${DOMAIN} without a server on IPv6` })
      .filter({ hasText: "Dockwell can't check IPv6 from the control server, and no other server could look." })
      .waitFor();
    await sheet
      .getByText("Visitors may still be sent to it until its record comes out, and for up to 1 minute after", {
        exact: false,
      })
      .waitFor();
    await sheet.getByText("No other proven server has room for the DigitalOcean reserved IP.").waitFor();
    const stop = sheet.getByRole("button", { name: /Stop serving anyway/ });
    if (await stop.isEnabled()) throw new Error("fleet guard: Stop serving anyway is enabled before the code is typed");
    await sheet.getByRole("textbox", { name: /^Type / }).fill(code);
    await shoot(page, "fleet-guard-refused-drain");
    await stop.click();
    for (let i = 0; i < 50 && applied.length === 0; i++) await page.waitForTimeout(100);
    if (applied[0] !== code) throw new Error(`fleet guard: apply carried ${JSON.stringify(applied)}, not ${code}`);

    step("fleet guard: the same, on a phone in zh-CN");
    // Away from the plan first, so switching the locale reloads nothing the flow answers.
    await page.goto(`${origin}/servers`);
    await setLocale(page, "zh-CN");
    await atWidth(page, { width: 390, height: 844 });
    try {
      sheet = await open();
      await sheet
        .getByRole("alert")
        .filter({ hasText: `这会使 ${DOMAIN} 在 IPv6 上没有服务器` })
        .waitFor();
      await sheet.getByText("其他已验证的服务器均无空位接收 DigitalOcean 预留 IP。").waitFor();
      await sheet.getByRole("button", { name: /仍然停止服务/ }).waitFor();
      const issues = await checkPhoneZh(page, "fleet-guard-refused-drain", {
        names: [DOMAIN, "IPv6", "IPv4", "DigitalOcean", "IP", "web-2"],
        // A field's name as the server's spec has it, which every plan of a host shows.
        allow: ["cordoned"],
      });
      if (issues.length > 0) throw new Error(`fleet guard: on a phone in zh-CN: ${JSON.stringify(issues)}`);
      await shoot(page, "fleet-guard-refused-drain-phone-zh");
    } finally {
      await setLocale(page, null);
      await atWidth(page, { width: 1440, height: 900 });
    }
  } finally {
    await page.unroute(getChange);
    await page.unroute(watchChange);
    await page.unroute(applyChange);
    cli("changes", "discard", id);
  }
}

// First, while the control server runs nothing a drain would move, so its plan says
// only what this flow is about.
export const flow: Flow = { order: 0.5, shard: 3, run: (page, run) => refusedDrain(page, run) };
