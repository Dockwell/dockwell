// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { type Timestamp, timestampFromDate, timestampMs } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ActorKind,
  ActorSchema,
  AlertRule_Condition,
  AlertRule_Severity,
  ChangeSchema,
  ChangeState,
  Connection,
  type CountEventsRequest,
  EventKind,
  FieldOp,
  GitHookOutcome,
  HealthState,
  type ListEventsRequest,
  PlanAction,
  PlanNoteSchema,
  PlannedResourceSchema,
  ProviderAction,
  ResourceSchema,
  Role,
  StepProgressSchema,
  StepState,
  Surface,
  TerminalEndReason,
  type UndoChangeRequest,
  type WatchChangeResponse,
  type WatchEventsRequest,
  type WatchEventsResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { act, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterAll, afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { expectAccessible } from "../../test/a11y";
import { aHealth, anApp } from "../../test/apps";
import { authState, mira as signedIn } from "../../test/auth";
import {
  applied,
  auditEvent,
  changeEvent,
  mira,
  moved,
  shopPlanned,
  since,
  snapshot,
  webPlanned,
} from "../../test/changes";
import { expectNamesLinked } from "../../test/links";
import { type Api, feed, onPhone, quietWatch, renderAt, untilAborted } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { foldFailures } from "./ActivityPage";

const HOUR = 3_600_000;
// Midday, so that what these say about "today" and "yesterday" holds at any hour:
// an hour ago is yesterday at 00:30, and 26 hours ago is two days back at 01:00.
vi.setSystemTime(new Date(2026, 10, 4, 12, 0));

async function* quietLogs(_req: unknown, ctx: { signal: AbortSignal }) {
  await untilAborted(ctx.signal);
  yield* [];
}

function feedOf(first: WatchEventsResponse) {
  return async function* watch(_req: unknown, ctx: { signal: AbortSignal }) {
    yield first;
    await untilAborted(ctx.signal);
  };
}

// Midday, so that what these say about "today" and "yesterday" holds at any hour:
// an hour ago is yesterday at 00:30, and 26 hours ago is two days back at 01:00.
vi.setSystemTime(new Date(2026, 10, 4, 12, 0));

const shop = applied(shopPlanned(), new Date(Date.now() - 2 * 60_000));
const shopEvent = changeEvent(shop);
const signIn = auditEvent({
  id: "evt_sign_in",
  action: "auth.sign_in",
  time: timestampFromDate(new Date(Date.now() - HOUR)),
});
const joined = auditEvent({
  id: "evt_join",
  kind: EventKind.SERVER,
  action: "server.join",
  time: timestampFromDate(new Date(Date.now() - 26 * HOUR)),
  actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
  surface: Surface.AUTOMATIC,
  subject: { id: "srv_1", name: "hz-1" },
});
const token = auditEvent({
  id: "evt_token",
  action: "token.create",
  time: timestampFromDate(new Date(Date.now() - 27 * HOUR)),
  subject: { id: "tok_1", name: "GitHub Actions deploy" },
});

function renderActivity(watch: ReturnType<typeof feed<WatchEventsResponse>>, api: Api = {}, path = "/activity") {
  return renderAt(path, { ...api, events: { watchEvents: watch.stream, ...api.events } });
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

afterAll(() => {
  vi.useRealTimers();
});

describe("Activity", () => {
  it("lists the timeline by day, newest first, and follows it live", async () => {
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([shopEvent, signIn, joined, token]));
    renderActivity(watch);

    expect(await screen.findByRole("heading", { level: 1, name: "Activity" })).toBeVisible();
    const today = await screen.findByRole("region", { name: "Today" });
    const rows = within(within(today).getByRole("table")).getAllByRole("row");
    expect(rows.map((r) => r.textContent)).toEqual([
      "EventByWhenActions",
      expect.stringMatching(/^Create the project shop2 to createMCMira Chen2 min ago/),
      expect.stringMatching(/^Signed inFrom the panelMCMira Chen1 h ago/),
    ]);
    const yesterday = screen.getByRole("region", { name: "Yesterday" });
    expect(yesterday).toHaveTextContent("hz-1 joined as the control server");
    expect(yesterday).toHaveTextContent("Created the API token GitHub Actions deploy");
    expect(within(yesterday).getByText(/· 2 events$/)).toBeVisible();
    await expectAccessible(document.body);

    // A new plan arrives, then goes when it is discarded.
    const planned = changeEvent(
      moved(shopPlanned(), {
        id: "chg_qa",
        summary: "Create the environment qa",
        createTime: timestampFromDate(new Date()),
      }),
    );
    act(() => watch.push(since([planned])));
    const row = await screen.findByRole("row", { name: /Create the environment qa/ });
    expect(row).toHaveTextContent("Planned");
    act(() => watch.push(since([], ["chg_qa"])));
    await waitFor(() => expect(screen.queryByRole("row", { name: /Create the environment qa/ })).toBeNull());
  });

  it("says how many each view holds, under the other filters, and counts again as events arrive (#639)", async () => {
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([shopEvent, signIn, joined, token]));
    const asked: CountEventsRequest[] = [];
    let changes = 1;
    renderActivity(watch, {
      events: {
        countEvents: (req: CountEventsRequest) => {
          asked.push(req);
          return {
            total: 3 + changes,
            counts: [
              { kind: EventKind.CHANGE, count: changes },
              { kind: EventKind.SERVER, count: 1 },
              { kind: EventKind.ACCESS, count: 2 },
            ],
          };
        },
      },
    });
    const view = (name: string) => screen.getByRole("radio", { name: new RegExp(`^${name}`) });
    await waitFor(() => expect(view("All")).toHaveTextContent("All, 4"));
    expect(view("Changes")).toHaveTextContent("Changes, 1");
    expect(view("Access")).toHaveTextContent("Access, 2");
    // A view with none says 0 rather than nothing.
    expect(view("Alerts")).toHaveTextContent("Alerts, 0");

    const planned = changeEvent(
      moved(shopPlanned(), {
        id: "chg_qa",
        summary: "Create the environment qa",
        createTime: timestampFromDate(new Date()),
      }),
    );
    changes = 2;
    const before = asked.length;
    act(() => watch.push(since([planned])));
    await waitFor(() => expect(view("Changes")).toHaveTextContent("Changes, 2"));
    expect(asked.length).toBeGreaterThan(before);
  });

  it("counts a burst of events once at its start and once after it, not for each (#639's review, M2)", async () => {
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([shopEvent, signIn, joined, token]));
    let asked = 0;
    renderActivity(watch, {
      events: {
        countEvents: () => {
          asked++;
          return { total: 4, counts: [{ kind: EventKind.CHANGE, count: 1 }] };
        },
      },
    });
    await waitFor(() => expect(asked).toBe(1));
    const burst = (id: string) =>
      changeEvent(moved(shopPlanned(), { id, summary: `Create ${id}`, createTime: timestampFromDate(new Date()) }));
    act(() => watch.push(since([burst("chg_a")])));
    await waitFor(() => expect(asked).toBe(2));
    act(() => watch.push(since([burst("chg_b")])));
    act(() => watch.push(since([burst("chg_c")])));
    await new Promise((r) => setTimeout(r, 1_000));
    expect(asked).toBe(2);
    await waitFor(() => expect(asked).toBe(3), { timeout: 7_000 });
  });

  it("says a count that stopped short at the newest events is at least that (#642's review, N1)", async () => {
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([joined]));
    renderActivity(watch, {
      events: {
        countEvents: () => ({ total: 10000, capped: true, counts: [{ kind: EventKind.SERVER, count: 9000 }] }),
      },
    });
    const view = (name: string) => screen.getByRole("radio", { name: new RegExp(`^${name}`) });
    await waitFor(() => expect(view("All")).toHaveTextContent("All, 10,000+"));
    expect(view("Servers")).toHaveTextContent("Servers, 9,000+");
  });

  it("counts under the page's other filters, as the list is read (#639)", async () => {
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([joined]));
    const asked: CountEventsRequest[] = [];
    renderActivity(
      watch,
      {
        events: {
          listEvents: () => ({ events: [joined] }),
          countEvents: (req: CountEventsRequest) => {
            asked.push(req);
            return { total: 1, counts: [{ kind: EventKind.SERVER, count: 1 }] };
          },
        },
      },
      "/activity?server=srv_1&kind=servers",
    );
    await waitFor(() => expect(asked[0]?.serverId).toBe("srv_1"));
    // The view chosen narrows the list, not the counts: each view still says its own.
    expect(screen.getByRole("radio", { name: /^Servers/ })).toHaveTextContent("Servers, 1");
  });

  it("shows accepted downtime in the timeline and the finished reboot step", async () => {
    const name = "shop.example.com";
    const resource = { kind: "server.host", scope: "srv_1", name: "host" };
    const step = { resourceId: "res_host", resource, action: PlanAction.UPDATE };
    const done = create(ChangeSchema, {
      id: "chg_reboot",
      summary: "Reboot web-1",
      state: ChangeState.APPLIED,
      plan: {
        waveRules: 2,
        waveConstraints: [{ kind: "fleet", name, acceptedDowntime: true, servers: ["srv_1"] }],
        servers: [
          {
            serverId: "srv_1",
            serverName: "web-1",
            steps: [{ ...step, reboot: {}, availability: [{ reason: "docker_ingress_accepted", names: [name] }] }],
          },
        ],
      },
      steps: [{ ...step, serverId: "srv_1", state: StepState.DONE }],
    });
    const brief = create(ChangeSchema, {
      id: done.id,
      summary: done.summary,
      state: done.state,
      plan: { waveConstraints: [{ kind: "fleet", name, acceptedDowntime: true }] },
    });
    renderAt(`/activity?event=${done.id}`, {
      events: { watchEvents: feedOf(snapshot([changeEvent(brief)])) },
      changes: { getChange: () => ({ change: done }) },
    });
    expect(await screen.findByRole("row", { name: /Downtime accepted for shop.example.com/ })).toBeVisible();
    expect(await screen.findByText("shop.example.com goes down during the restart. Downtime accepted")).toBeVisible();
  });

  it("opens a change beside the list, with its plan, and undoes it with a plan of its own", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([shopEvent, signIn]));
    const undos: UndoChangeRequest[] = [];
    const undo = moved(shopPlanned(), {
      id: "chg_undo",
      summary: "Undo Create the project shop",
      reverts: "chg_shop",
    });
    if (undo.plan?.summary) undo.plan.summary.create = 0;
    if (undo.plan?.summary) undo.plan.summary.destroy = 2;
    for (const r of undo.plan?.resources ?? []) r.action = 5;
    const { router } = renderActivity(watch, {
      changes: {
        getChange: () => ({ change: shop }),
        undoChange: (req) => {
          undos.push(req);
          return { change: undo };
        },
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });

    await user.click(await screen.findByRole("row", { name: /Create the project shop/ }));
    await waitFor(() => expect(router.state.location.search).toEqual({ event: "chg_shop" }));
    const detail = await screen.findByRole("region", { name: "Create the project shop" });
    expect(detail).toHaveTextContent("Mira Chen");
    expect(detail).toHaveTextContent("The panel");
    expect(detail).toHaveTextContent("3f9a1c2b");
    expect(await within(detail).findByText("production")).toBeVisible();
    await expectAccessible(document.body);

    await user.click(within(detail).getByRole("button", { name: "Undo this change" }));
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(undos).toEqual([expect.objectContaining({ id: "chg_shop" })]);
    await within(sheet).findByText("to delete");
    expect(sheet).toHaveTextContent("Undo Create the project shop");
    expect(sheet).toHaveTextContent("2 to delete");
  });

  it("folds a failed change's rollback and alert into its row, and links the alert from it (#802)", async () => {
    const user = userEvent.setup();
    const at = (min: number) => new Date(Date.now() - min * 60_000);
    const failed = moved(applied(shopPlanned(), at(5)), {
      id: "chg_fail",
      summary: "Create route blog-web",
      state: ChangeState.FAILED,
      rolledBackBy: "chg_back",
    });
    const back = moved(applied(shopPlanned(), at(4)), {
      id: "chg_back",
      summary: "Roll back: Create route blog-web",
      rollback: true,
      reverts: "chg_fail",
    });
    const alert = auditEvent({
      id: "evt_alert",
      kind: EventKind.ALERT,
      action: "alert.firing",
      time: timestampFromDate(at(3)),
      actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
      surface: Surface.AUTOMATIC,
      alert: { id: "alt_1", title: "A change failed: Create route blog-web", path: "/changes/chg_fail" },
    });
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([alert, changeEvent(back), changeEvent(failed), shopEvent]));
    renderActivity(watch, {
      changes: { getChange: () => ({ change: failed }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const row = await screen.findByRole("row", { name: /Create route blog-web/ });
    expect(row).toHaveTextContent("Rollback made");
    expect(row).toHaveTextContent("Alert opened");
    expect(screen.queryByRole("row", { name: /Roll back: Create route blog-web/ })).toBeNull();
    expect(screen.queryByRole("row", { name: /A change failed/ })).toBeNull();
    // The day counts what happened, folded or not.
    expect(screen.getByText(/· 4 events$/)).toBeVisible();
    await user.click(row);
    const detail = await screen.findByRole("region", { name: /Create route blog-web/ });
    expect(within(detail).getByRole("link", { name: "A change failed: Create route blog-web" })).toHaveAttribute(
      "href",
      "/alerts/alt_1",
    );
  });

  it("keeps a rollback and an alert as rows of their own where the failure isn't listed (#802)", () => {
    const back = changeEvent(moved(shop, { id: "chg_back", rollback: true, reverts: "chg_gone" }));
    const alert = auditEvent({ id: "evt_alert", kind: EventKind.ALERT, alert: { path: "/changes/chg_gone" } });
    const { shown, folded } = foldFailures([alert, back, shopEvent]);
    expect(shown.map((e) => e.id)).toEqual(["evt_alert", "chg_back", "chg_shop"]);
    expect(folded.size).toBe(0);
  });

  it("says why Dockwell rolled a change back, where a person reads the rollback", async () => {
    const user = userEvent.setup();
    const said =
      "web runs, but fails its health check: GET /healthz on port 8080 answered 503 Service Unavailable. Fix what it answers, or the check, then try again.";
    const watch = feed<WatchEventsResponse>();
    watch.push(
      snapshot([
        changeEvent(
          moved(shop, {
            id: "chg_back",
            summary: "Roll back Deploy web",
            rollback: true,
            reverts: "chg_shop",
            because: said,
          }),
        ),
      ]),
    );
    renderActivity(watch);
    await user.click(await screen.findByText("Roll back Deploy web"));
    const why = await screen.findByText(/Dockwell made this change because of what failed/);
    expect(why.closest(".plan-because")).toHaveTextContent(said);
  });

  it("leads from a change to a secret, and from a reveal, to the variables and secrets", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchEventsResponse>();
    const rotation = moved(shop, { id: "chg_rotate", summary: "Rotate the database password" });
    if (rotation.plan) {
      rotation.plan.resources = [
        create(PlannedResourceSchema, {
          id: "sec_db",
          resource: { kind: "secret", scope: "env_prod", name: "DB_PASSWORD" },
          action: PlanAction.UPDATE,
          changes: [{ path: "value", op: FieldOp.MODIFIED, sensitive: true }],
        }),
      ];
    }
    const reveal = auditEvent({
      id: "evt_reveal",
      action: "secret.reveal",
      time: timestampFromDate(new Date(Date.now() - 2 * HOUR)),
      subject: { id: "sec_db", name: "DB_PASSWORD", scope: "env_staging" },
    });
    watch.push(snapshot([changeEvent(rotation), reveal]));
    const { router } = renderActivity(watch, {
      changes: { getChange: () => ({ change: rotation }), watchChange: feed<WatchChangeResponse>().stream },
      variables: { listVariables: () => ({ environmentId: "env_prod" }) },
    });

    await user.click(await screen.findByRole("row", { name: /Revealed the secret DB_PASSWORD/ }));
    // One link, to the environment the secret lives in.
    expect(await screen.findAllByRole("link", { name: "Open Variables" })).toHaveLength(1);
    await user.click(screen.getByRole("link", { name: "Open Variables" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/variables"));
    expect(router.state.location.search).toEqual({ environment: "env_staging" });

    await act(() => router.navigate({ to: "/activity", search: { event: "chg_rotate" } }));
    const detail = await screen.findByRole("region", { name: "Rotate the database password" });
    expect(await within(detail).findByText("DB_PASSWORD")).toBeVisible();
    expect(within(detail).getAllByRole("link", { name: "Open Variables" })).toHaveLength(1);
    await user.click(within(detail).getByRole("link", { name: "Open Variables" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ environment: "env_prod" }));
  });

  it("says what each write at Cloudflare did, and when one replaced an edit made there", async () => {
    const on = { id: "rte_wiki", name: "wiki", scope: "env_prod" };
    const write = (id: string, action: ProviderAction, name: string, target: string, minutes: number) =>
      auditEvent({
        id,
        kind: EventKind.CHANGE,
        action: "cloudflare.write",
        time: timestampFromDate(new Date(Date.now() - minutes * 60_000)),
        subject: on,
        cloudflare: { provider: "cloudflare", target, name, action, changeId: "chg_1" },
      });
    const events = [
      write("evt_record", ProviderAction.CREATE_RECORD, "wiki.example.com", "example.com", 1),
      write("evt_delete", ProviderAction.DELETE_RECORD, "docs.example.com", "example.com", 2),
      write("evt_rule", ProviderAction.REMOVE_RULE, "*.example.com", "web-1", 3),
      auditEvent({
        id: "evt_replaced",
        kind: EventKind.HEALTH,
        action: "cloudflare.replaced",
        time: timestampFromDate(new Date(Date.now() - 4 * 60_000)),
        subject: on,
        cloudflare: {
          provider: "cloudflare",
          target: "web-1",
          name: "*.example.com",
          action: ProviderAction.ADD_RULE,
          version: 9,
          readVersion: 7,
        },
      }),
      auditEvent({
        id: "evt_replaced_removing",
        kind: EventKind.HEALTH,
        action: "cloudflare.replaced",
        time: timestampFromDate(new Date(Date.now() - 6 * 60_000)),
        subject: on,
        cloudflare: {
          provider: "cloudflare",
          target: "web-2",
          name: "*.example.org",
          action: ProviderAction.REMOVE_RULE,
          version: 4,
          readVersion: 2,
        },
      }),
      auditEvent({
        id: "evt_gone",
        kind: EventKind.HEALTH,
        action: "cloudflare.gone",
        time: timestampFromDate(new Date(Date.now() - 5 * 60_000)),
        subject: on,
        cloudflare: {
          provider: "cloudflare",
          target: "example.com",
          name: "wiki.example.com",
          action: ProviderAction.CREATE_RECORD,
          drift: true,
        },
      }),
    ];
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot(events));
    renderActivity(watch);
    await screen.findByRole("row", { name: /Published wiki\.example\.com at Cloudflare, in example\.com/ });
    await screen.findByRole("row", { name: /Removed docs\.example\.com's DNS record at Cloudflare, in example\.com/ });
    await screen.findByRole("row", { name: /Removed \*\.example\.com from the tunnel web-1/ });
    await screen.findByRole("row", { name: /Replaced an edit to web-1 made in Cloudflare, adding \*\.example\.com/ });
    await screen.findByRole("row", { name: /wiki\.example\.com is gone from example\.com at Cloudflare/ });
    await screen.findByRole("row", { name: /Replaced an edit to web-2 made in Cloudflare, removing \*\.example\.org/ });
  });

  it("says when a certificate's key went to a server, and when a server that went had its keys revoked", async () => {
    const on = { id: "srv_1", name: "hz-1" };
    const events = [
      auditEvent({ id: "evt_revoke", kind: EventKind.ACCESS, action: "certificate.revoke", subject: on }),
      auditEvent({
        id: "evt_deliver",
        kind: EventKind.ACCESS,
        action: "certificate.deliver",
        time: timestampFromDate(new Date(Date.now() - HOUR)),
        subject: on,
      }),
    ];
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot(events));
    renderActivity(watch);
    await screen.findByRole("row", { name: /Revoked a certificate's key hz-1 had, as it's gone/ });
    await screen.findByRole("row", { name: /Sent a certificate's key, proven by DNS, to hz-1/ });
  });

  it("says who chose to take on an app with a guessable database password, naming the app and never the password", async () => {
    const events = [
      auditEvent({
        id: "evt_guess",
        kind: EventKind.ACCESS,
        action: "service.take_on_guessable_password",
        subject: { id: "svc_db", name: "db", scope: "env_prod" },
      }),
      auditEvent({
        id: "evt_guess_planned",
        kind: EventKind.ACCESS,
        action: "service.take_on_guessable_password",
        time: timestampFromDate(new Date(Date.now() - HOUR)),
        subject: { id: "svc_new" },
      }),
    ];
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot(events));
    renderActivity(watch);
    await screen.findByRole("row", { name: /Chose to take on db with a password or key anyone can guess/ });
    await screen.findByRole("row", { name: /Chose to take on an app with a password or key anyone can guess/ });
  });

  it("says in plain words what the fleet changed on its own: paths between servers, and apps reached by their fleet addresses", async () => {
    const user = userEvent.setup();
    const dockwell = create(ActorSchema, { kind: ActorKind.DOCKWELL, name: "Dockwell" });
    const evidence = (from: string, to: string, endpoint: string) => ({
      fromServer: from,
      toServer: to,
      kind: "public_ipv4",
      endpoint,
      outcome: "passed",
      rttMicros: 1400,
    });
    const paths = moved(applied(shopPlanned(), new Date(Date.now() - 4 * 60_000)), {
      id: "chg_paths",
      summary: "Select measured private network paths",
      proposedBy: dockwell,
      proposedVia: Surface.AUTOMATIC,
      appliedBy: dockwell,
      appliedVia: Surface.AUTOMATIC,
    });
    if (paths.plan) {
      paths.plan.notes = [
        create(PlanNoteSchema, {
          reason: "mesh_path_changed",
          message: "web-1 and web-2 changed from Dockwell relay (198.51.100.9:51821) to Public IPv4",
          meshPath: {
            firstServer: "web-1",
            secondServer: "web-2",
            kind: "public_ipv4",
            endpoints: ["198.51.100.7:51820", "198.51.100.8:51820"],
            tests: [evidence("web-2", "web-1", "198.51.100.7:51820")],
            previousKind: "relay",
            previousEndpoints: ["198.51.100.9:51821"],
          },
        }),
      ];
    }
    const retired = auditEvent({
      id: "evt_retired",
      kind: EventKind.CHANGE,
      action: "fleet.address_only_retired",
      time: timestampFromDate(new Date(Date.now() - 10 * 60_000)),
      actor: dockwell,
      surface: Surface.AUTOMATIC,
      // As the API gives it: a change, about the app by its ID (ADR 0129).
      subject: { id: "svc_01M8WT7TP1PCJ1J7F1R801RG32", name: "shop", scope: "env_01M8WT7TP1PCJ1J7F1R801RG30" },
    });
    // The same change failed, and an undo of the applied one, which names it in the panel's words too.
    const failed = moved(paths, { id: "chg_paths_failed", state: ChangeState.FAILED, error: "web-2 didn't answer" });
    const undo = moved(applied(shopPlanned(), new Date(Date.now() - 2 * 60_000)), {
      id: "chg_paths_undo",
      summary: "Undo Select measured private network paths",
      reverts: "chg_paths",
    });
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([changeEvent(undo), changeEvent(paths), changeEvent(failed), retired]));
    renderActivity(watch, {
      changes: { getChange: (req) => ({ change: req.id === failed.id ? failed : req.id === undo.id ? undo : paths }) },
    });

    await screen.findByRole("row", { name: /shop is now reached by its fleet addresses alone, from every server/ });
    await screen.findByRole("row", { name: /Undo: Move web-1 and web-2 to a tested private network path/ });
    const moves = await screen.findAllByRole("row", { name: /^Move web-1 and web-2 to a tested private network path/ });
    const done = moves.find((row) => !row.textContent?.includes("Failed"));
    if (!done) throw new Error("no row for the applied path change");
    await user.click(done);
    const detail = await screen.findByRole("region", {
      name: "Move web-1 and web-2 to a tested private network path",
    });
    const listed = await within(detail).findByRole("list", { name: "Paths" });
    expect(within(listed).getByText("web-1 and web-2 moved from Dockwell relay to Public IPv4")).toBeVisible();
    expect(
      within(listed).getByText("From 198.51.100.9:51821 to 198.51.100.7:51820 and 198.51.100.8:51820"),
    ).toBeVisible();
    expect(within(listed).getByText("web-2 to web-1 over Public IPv4 (Answered in 1.4 ms)")).toBeVisible();
    // The control plane's English summary gives way to the panel's words.
    expect(screen.queryByText(/Select measured private network paths/)).not.toBeInTheDocument();

    // A change that failed says what it does, not that it did.
    await user.click(await screen.findByRole("row", { name: /^Move web-1 and web-2 .*Failed/ }));
    const failedDetail = await screen.findByRole("region", {
      name: "Move web-1 and web-2 to a tested private network path",
    });
    const failedMoves = await within(failedDetail).findByRole("list", { name: "Paths" });
    expect(within(failedMoves).getByText("Move web-1 and web-2 from Dockwell relay to Public IPv4")).toBeVisible();
  });

  it("says what a server's public address was set to, and what it was, so it can be put back", async () => {
    const on = { id: "srv_1", name: "hz-1" };
    const events = [
      auditEvent({
        id: "evt_clear",
        action: "server.public_address_clear",
        subject: on,
        publicAddress: { previous: "198.51.100.8" },
      }),
      auditEvent({
        id: "evt_change",
        action: "server.public_address",
        time: timestampFromDate(new Date(Date.now() - HOUR)),
        subject: on,
        publicAddress: { address: "198.51.100.8", previous: "198.51.100.7" },
      }),
      auditEvent({
        id: "evt_set",
        action: "server.public_address",
        time: timestampFromDate(new Date(Date.now() - 2 * HOUR)),
        subject: on,
        publicAddress: { address: "198.51.100.7" },
      }),
    ];
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot(events));
    renderActivity(watch);
    await screen.findByRole("row", { name: /Cleared the public address of hz-1, which was 198\.51\.100\.8/ });
    await screen.findByRole("row", {
      name: /Set the public address of hz-1 to 198\.51\.100\.8, which was 198\.51\.100\.7/,
    });
    await screen.findByRole("row", { name: /Set the public address of hz-1 to 198\.51\.100\.7(?!,)/ });
  });

  it("lists the fleet under Fleet: a server going down and coming back, read from the control plane (#1049)", async () => {
    const web3 = { id: "srv_3", name: "web-3" };
    const went = new Date(Date.now() - 30 * 60_000);
    const came = new Date(went.getTime() + 12 * 60_000);
    const down = auditEvent({
      id: "evt_down",
      kind: EventKind.SERVER,
      action: "server.down",
      time: timestampFromDate(new Date(went.getTime() + 60_000)),
      actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
      surface: Surface.AUTOMATIC,
      subject: web3,
      outage: { serverName: "web-3", downTime: timestampFromDate(went) },
    });
    const back = auditEvent({
      id: "evt_back",
      kind: EventKind.SERVER,
      action: "server.back",
      time: timestampFromDate(new Date(came.getTime() + 30_000)),
      actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
      surface: Surface.AUTOMATIC,
      subject: web3,
      outage: { serverName: "web-3", downTime: timestampFromDate(went), backTime: timestampFromDate(came) },
    });
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([back, down, shopEvent, joined]));
    const listed: { kinds: EventKind[] }[] = [];
    const user = userEvent.setup();
    // web-3 has gone down again since, as the fleet the shell watches says.
    const fleetWatch = feed<WatchServersResponse>();
    fleetWatch.push(
      changed(
        aServer({
          id: "srv_3",
          name: "web-3",
          connection: Connection.UNREACHABLE,
          lastSeenTime: timestampFromDate(new Date(Date.now() - 3 * 60_000)),
        }),
      ),
      snapshotComplete,
    );
    renderActivity(
      watch,
      {
        servers: { watchServers: fleetWatch.stream },
        events: {
          listEvents: (req: { kinds: EventKind[] }) => {
            listed.push(req);
            return { events: [back, down, joined] };
          },
          countEvents: () => ({
            total: 4,
            counts: [
              { kind: EventKind.CHANGE, count: 1 },
              { kind: EventKind.SERVER, count: 3 },
              { kind: EventKind.FLEET, count: 3 },
            ],
          }),
        },
      },
      "/activity?kind=fleet",
    );
    const view = (name: string) => screen.getByRole("radio", { name: new RegExp(`^${name}`) });
    await waitFor(() => expect(view("Fleet")).toHaveTextContent("Fleet, 3"));
    expect(view("Fleet")).toBeChecked();
    // The control plane says what's the fleet's, as only it knows a change's place in it.
    await waitFor(() => expect(listed.some((r) => r.kinds.includes(EventKind.FLEET))).toBe(true));
    await screen.findByRole("row", { name: /web-3 went down/ });
    expect(screen.queryByRole("row", { name: new RegExp(shop.summary) })).toBeNull();
    await user.click(await screen.findByRole("row", { name: /web-3 is back, after 12 min down/ }));
    const detail = await screen.findByRole("region", { name: /web-3 is back/ });
    expect(within(detail).getByText("Down for")).toBeVisible();
    expect(within(detail).getByRole("link", { name: "web-3" })).toHaveAttribute("href", "/servers/srv_3");
    // How it is now, in the word every fleet screen has for it, with the command that starts it again.
    expect(within(detail).getByText("Now")).toBeVisible();
    expect(await within(detail).findByText("Down")).toBeVisible();
    expect(within(detail).getByText("Last heard 3 min ago")).toBeVisible();
    expect(within(detail).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
  });

  it("picks the kind of event from a select on a phone, where eight tabs don't fit (#1049, G4)", async () => {
    onPhone();
    const user = userEvent.setup();
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([joined]));
    renderActivity(watch);
    const kind = await screen.findByRole("combobox", { name: "Event type" });
    expect(screen.queryByRole("radiogroup", { name: "Event type" })).toBeNull();
    expect(
      within(kind)
        .getAllByRole("option")
        .map((o) => o.textContent?.split(" · ")[0]),
    ).toEqual(["All", "Changes", "Servers", "Fleet", "Access", "Health", "Backups", "Alerts"]);
    await user.selectOptions(kind, "fleet");
    expect(kind).toHaveValue("fleet");
  });

  it("opens a server's outage on a phone in a sheet, with the facts the wide screen shows (the review's H6)", async () => {
    onPhone();
    const user = userEvent.setup();
    const went = new Date(Date.now() - 30 * 60_000);
    const came = new Date(went.getTime() + 12 * 60_000);
    const back = auditEvent({
      id: "evt_back",
      kind: EventKind.SERVER,
      action: "server.back",
      time: timestampFromDate(new Date(came.getTime() + 30_000)),
      actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
      surface: Surface.AUTOMATIC,
      subject: { id: "srv_3", name: "web-3" },
      outage: { serverName: "web-3", downTime: timestampFromDate(went), backTime: timestampFromDate(came) },
    });
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([back, joined]));
    renderActivity(watch);
    await user.click(await screen.findByRole("button", { name: "web-3 is back, after 12 min down" }));
    const sheet = await screen.findByRole("dialog");
    expect(within(sheet).getByText("Last heard")).toBeVisible();
    expect(within(sheet).getByText("Came back")).toBeVisible();
    expect(within(sheet).getByText("Down for")).toBeVisible();
    expect(within(sheet).getByText("12 min")).toBeVisible();
    expect(within(sheet).getByRole("link", { name: "web-3" })).toHaveAttribute("href", "/servers/srv_3");
  });

  it("says what a server was renamed from and to, as the names were then", async () => {
    // The subject reads as it's named now; each entry keeps the names it had then (ADR 0128).
    const on = { id: "srv_1", name: "edge-1" };
    const events = [
      auditEvent({
        id: "evt_again",
        action: "server.rename",
        subject: on,
        setting: { setting: "server.name", value: "edge-1", previous: "web-1" },
      }),
      auditEvent({
        id: "evt_first",
        action: "server.rename",
        time: timestampFromDate(new Date(Date.now() - HOUR)),
        subject: on,
        setting: { setting: "server.name", value: "web-1", previous: "hz-1-2" },
      }),
    ];
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot(events));
    renderActivity(watch);
    await screen.findByRole("row", { name: /Renamed web-1 to edge-1/ });
    await screen.findByRole("row", { name: /Renamed hz-1-2 to web-1/ });
  });

  it("says when a server's agent was sent variables and secrets to keep, and what a new cache can mean", async () => {
    const on = { id: "srv_1", name: "hz-1" };
    const events = [
      auditEvent({
        id: "evt_new",
        action: "server.desired_sent",
        kind: EventKind.SERVER,
        subject: on,
        desiredSent: { resources: 4, withValues: 1, newCache: true, serverName: "hz-1" },
      }),
      auditEvent({
        id: "evt_sent",
        action: "server.desired_sent",
        kind: EventKind.SERVER,
        time: timestampFromDate(new Date(Date.now() - HOUR)),
        subject: on,
        desiredSent: { resources: 5, withValues: 3, serverName: "hz-1" },
      }),
    ];
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot(events));
    renderActivity(watch, {}, "/activity?event=evt_new");
    await screen.findByRole("row", {
      name: /Sent hz-1's agent the variables and secrets of 3 resources it runs, to keep while the control plane is away/,
    });
    await screen.findByRole("row", {
      name: /hz-1's agent has a new cache, and was sent the variables and secrets of 1 resource it runs/,
    });
    const detail = await screen.findByRole("region", { name: /hz-1's agent has a new cache/ });
    expect(within(detail).getByText("4")).toBeVisible();
    expect(
      within(detail).getByText(
        /If neither happened, something else may hold this server's identity: remove hz-1 from the fleet and join it again/,
      ),
    ).toBeVisible();
  });

  it("says plainly when a server's agent is sent values for the first time, and what it keeps that isn't on record", async () => {
    const on = { id: "srv_1", name: "hz-1" };
    const watch = feed<WatchEventsResponse>();
    watch.push(
      snapshot([
        auditEvent({
          id: "evt_unknown",
          action: "server.desired_unknown",
          kind: EventKind.SERVER,
          subject: on,
          desiredSent: { unknown: 2, serverName: "hz-1" },
        }),
        auditEvent({
          id: "evt_first",
          action: "server.desired_sent",
          kind: EventKind.SERVER,
          time: timestampFromDate(new Date(Date.now() - HOUR)),
          subject: on,
          desiredSent: { resources: 3, withValues: 2, firstCache: true, serverName: "hz-1" },
        }),
      ]),
    );
    renderActivity(watch, {}, "/activity?event=evt_unknown");
    const first = await screen.findByRole("row", {
      name: /Sent hz-1's agent, which kept none before, the variables and secrets of 2 resources it runs/,
    });
    expect(first).not.toHaveTextContent(/new cache/);
    const detail = await screen.findByRole("region", {
      name: /hz-1's agent keeps 2 resources this control plane has no record of at that revision, and they were left as they are/,
    });
    expect(within(detail).getByText(/may be the only copy of what runs there/)).toBeVisible();
    expect(within(detail).queryByText("Resources sent")).toBeNull();
  });

  it("says what a server's agent did on its own while the control plane was away, and why it couldn't", async () => {
    const on = { id: "srv_1", name: "hz-1" };
    const at = (hours: number) => timestampFromDate(new Date(Date.now() - hours * HOUR));
    const reconciled = (id: string, action: string, hours: number, more: object) =>
      auditEvent({
        id,
        action,
        kind: EventKind.SERVER,
        time: at(hours),
        subject: on,
        reconciled: { serverName: "hz-1", kind: "service", name: "web", ...more },
      });
    const watch = feed<WatchEventsResponse>();
    watch.push(
      snapshot([
        reconciled("evt_wait", "server.reconciled_waiting", 0, { reason: "its image is gone" }),
        reconciled("evt_made", "server.reconciled_made", 1, {}),
        reconciled("evt_started", "server.reconciled_started", 2, {}),
        reconciled("evt_dropped", "server.reconciled_dropped", 3, { name: "", dropped: 4 }),
      ]),
    );
    renderActivity(watch, {}, "/activity?event=evt_wait");
    await screen.findByRole("row", { name: /hz-1 made web again while the control plane was away/ });
    await screen.findByRole("row", { name: /hz-1 started web again on its own/ });
    await screen.findByRole("row", {
      name: /hz-1 dropped 4 entries of what it did while the control plane was away, as it keeps 500/,
    });
    const detail = await screen.findByRole("region", {
      name: /hz-1 left web as it is, and says why/,
    });
    expect(within(detail).getByText("its image is gone")).toBeVisible();
  });

  it("links the app that needs a start to its existing Start control", async () => {
    const app = anApp("web", "nginx");
    const other = anApp(
      "web",
      "nginx",
      {},
      { id: "svc_other", resource: { kind: "service", scope: "env_qa", name: "web" } },
    );
    const reason = "The server's clock changed, so Dockwell can't tell whether someone stopped the app.";
    renderAt("/activity?event=evt_clock_wait", {
      events: {
        watchEvents: feedOf(
          snapshot([
            auditEvent({
              id: "evt_clock_wait",
              action: "server.reconciled_waiting",
              kind: EventKind.SERVER,
              subject: { id: "srv_1", name: "hz-1" },
              reconciled: { serverName: "hz-1", kind: "service", scope: app.resource?.scope, name: "web", reason },
            }),
          ]),
        ),
      },
      services: { listServices: () => ({ services: [other, app] }) },
      health: { listHealth: () => ({ services: [aHealth(app.id, { state: HealthState.NOT_RUNNING })] }) },
    });
    expect(await screen.findByText(reason)).toBeVisible();
    const appLink = await screen.findByRole("link", { name: "Open the app" });
    expect(appLink).toHaveAttribute("href", "/apps/svc_web");
    await userEvent.setup().click(appLink);
    expect(await screen.findByRole("button", { name: "Start" })).toBeVisible();
  });

  it.each([
    ["Docker's record of the stop doesn't match the app's current state.", "Docker 的停止记录与应用的当前状态不符。"],
    [
      "The server's clock changed, so Dockwell can't tell whether someone stopped the app.",
      "服务器的时钟发生了变化，Dockwell 无法确认应用是否由人工停止。",
    ],
  ])("translates the recovery reason %s and its link", async (reason, translated) => {
    await activateLocale("zh-CN");
    try {
      renderAt("/activity?event=evt_container_wait", {
        events: {
          watchEvents: feedOf(
            snapshot([
              auditEvent({
                id: "evt_container_wait",
                action: "server.reconciled_waiting",
                kind: EventKind.SERVER,
                subject: { id: "srv_1", name: "hz-1" },
                reconciled: { serverName: "hz-1", kind: "container", name: "web", reason },
              }),
            ]),
          ),
        },
      });
      expect(await screen.findByText(translated)).toBeVisible();
      expect(await screen.findByRole("link", { name: "打开容器列表" })).toHaveAttribute(
        "href",
        "/servers/srv_1/docker/containers",
      );
      expect(screen.queryByText(reason)).toBeNull();
    } finally {
      await activateLocale("en");
    }
  });

  it("says what the install's settings were set to, and what they were, so they can be put back", async () => {
    const at = (hours: number) => timestampFromDate(new Date(Date.now() - hours * HOUR));
    const events = [
      auditEvent({ id: "evt_n3", action: "settings.name", setting: { setting: "name", previous: "Acme web" } }),
      auditEvent({
        id: "evt_n2",
        action: "settings.name",
        time: at(1),
        setting: { setting: "name", value: "Acme web", previous: "Acme" },
      }),
      auditEvent({ id: "evt_n1", action: "settings.name", time: at(2), setting: { setting: "name", value: "Acme" } }),
      auditEvent({
        id: "evt_z3",
        action: "settings.time_zone",
        time: at(3),
        setting: { setting: "time_zone", previous: "UTC" },
      }),
      auditEvent({
        id: "evt_z2",
        action: "settings.time_zone",
        time: at(4),
        setting: { setting: "time_zone", value: "UTC", previous: "Europe/Amsterdam" },
      }),
      auditEvent({
        id: "evt_z1",
        action: "settings.time_zone",
        time: at(5),
        setting: { setting: "time_zone", value: "Europe/Amsterdam" },
      }),
    ];
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot(events));
    renderActivity(watch);
    await screen.findByRole("row", { name: /Cleared this install's name, which was Acme web/ });
    await screen.findByRole("row", { name: /Named this install Acme web, which was Acme(?! web)/ });
    await screen.findByRole("row", { name: /Named this install Acme(?!,| web)/ });
    await screen.findByRole("row", {
      name: /Cleared the time zone for new schedules, which was UTC, so they start in UTC/,
    });
    await screen.findByRole("row", { name: /Set the time zone for new schedules to UTC, which was Europe\/Amsterdam/ });
    await screen.findByRole("row", { name: /Set the time zone for new schedules to Europe\/Amsterdam(?!,)/ });
  });

  it("says who had a terminal on a server, as whom, for how long and how it ended, and never what was typed", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchEventsResponse>();
    const on = { id: "srv_1", name: "hz-1" };
    const opened = new Date(Date.now() - 2 * HOUR);
    const opening = auditEvent({
      id: "evt_open",
      kind: EventKind.SERVER,
      action: "terminal.open",
      time: timestampFromDate(opened),
      subject: on,
      terminal: { id: "trm_1", title: "root@hz-1", openTime: timestampFromDate(opened) },
    });
    const closing = auditEvent({
      id: "evt_close",
      kind: EventKind.SERVER,
      action: "terminal.close",
      time: timestampFromDate(new Date(opened.getTime() + 12 * 60_000)),
      subject: on,
      terminal: {
        id: "trm_1",
        title: "root@hz-1",
        openTime: timestampFromDate(opened),
        end: { reason: TerminalEndReason.IDLE, time: timestampFromDate(new Date(opened.getTime() + 12 * 60_000)) },
      },
    });
    const unconfirmed = auditEvent({
      id: "evt_unconfirmed_terminal",
      kind: EventKind.SERVER,
      action: "terminal.open_unconfirmed",
      time: timestampFromDate(new Date(Date.now() - 3 * HOUR)),
      subject: on,
      terminal: { error: "asked for a passkey, and none came" },
    });
    const failed = auditEvent({
      id: "evt_open_failed",
      kind: EventKind.SERVER,
      action: "terminal.open_failed",
      time: timestampFromDate(new Date(Date.now() - 4 * HOUR)),
      subject: on,
      terminal: { id: "trm_0", error: "hz-1 has 8 terminals open" },
    });
    const inContainer = auditEvent({
      id: "evt_shell",
      kind: EventKind.SERVER,
      action: "terminal.open",
      time: timestampFromDate(new Date(Date.now() - 5 * HOUR)),
      subject: on,
      terminal: { id: "trm_2", title: "node@web-1", container: "web-1" },
    });
    watch.push(snapshot([closing, opening, unconfirmed, failed, inContainer]));
    renderActivity(watch);
    await screen.findByRole("row", { name: /Opened a shell in web-1 on hz-1/ });

    await screen.findByRole("row", { name: /Opened a terminal on hz-1, as root@hz-1/ });
    await screen.findByRole("row", { name: /Asked for a passkey to open a terminal on hz-1, and none came/ });
    await screen.findByRole("row", { name: /Couldn't open a terminal on hz-1/ });
    await user.click(await screen.findByRole("row", { name: /Closed a terminal on hz-1, open 12 min/ }));
    const detail = await screen.findByRole("region", { name: /Closed a terminal on hz-1/ });
    expect(within(detail).getByText("trm_1")).toBeInTheDocument();
    expect(within(detail).getByText("root@hz-1")).toBeInTheDocument();
    expect(
      within(detail).getByText(
        "Nothing was typed into it for an hour, so its shell hung up, rather than leave a root shell open.",
      ),
    ).toBeInTheDocument();
  });

  it("is one row for the same file read again and again, saying how often, and the day counts each", async () => {
    const user = userEvent.setup();
    const on = { id: "srv_1", name: "hz-1" };
    const read = (id: string, minutesAgo: number, path = "/etc/os-release", actor?: typeof signIn.actor) =>
      auditEvent({
        id,
        action: "file.read",
        time: timestampFromDate(new Date(Date.now() - minutesAgo * 60_000)),
        subject: { ...on, path },
        ...(actor ? { actor } : {}),
      });
    renderAt("/activity", {
      events: {
        watchEvents: feedOf(
          snapshot([
            read("evt_r1", 1),
            read("evt_r2", 2),
            read("evt_r3", 4),
            // Another file, then the same one again but long after: rows of their own.
            read("evt_other", 5, "/etc/hosts"),
            read("evt_r4", 6),
            read("evt_r5", 30),
          ]),
        ),
        listEvents: () => ({}),
      },
    });
    const rows = await screen.findAllByRole("row", { name: /Read \/etc\/os-release on hz-1/ });
    expect(rows).toHaveLength(3);
    expect(rows[0]).toHaveTextContent("3 times");
    expect(rows[1]).not.toHaveTextContent("times");
    expect(screen.getByRole("row", { name: /Read \/etc\/hosts on hz-1/ })).toBeVisible();
    expect(screen.getByText(/· 6 events$/)).toBeVisible();
    await user.click(rows[0] as HTMLElement);
    const detail = await screen.findByRole("region", { name: /Read \/etc\/os-release on hz-1/ });
    expect(detail).toHaveTextContent("Times3, from 11:56 to 11:59");
  });

  it("keeps repeated reads on their own local calendar day", async () => {
    const today = new Date(Date.now());
    today.setHours(0, 2, 0, 0);
    const read = (id: string, at: Date) =>
      auditEvent({
        id,
        action: "file.read",
        time: timestampFromDate(at),
        subject: { id: "srv_1", name: "hz-1", path: "/etc/os-release" },
      });
    renderAt("/activity", {
      events: {
        watchEvents: feedOf(
          snapshot([read("evt_today", today), read("evt_yesterday", new Date(today.getTime() - 4 * 60_000))]),
        ),
        listEvents: () => ({}),
      },
    });
    expect(await screen.findAllByRole("row", { name: /Read \/etc\/os-release on hz-1/ })).toHaveLength(2);
    for (const day of ["Today", "Yesterday"]) {
      const section = screen.getByRole("region", { name: day });
      expect(within(section).getByText(/· 1 event$/)).toBeVisible();
      expect(within(section).getByRole("row", { name: /Read \/etc\/os-release on hz-1/ })).not.toHaveTextContent(
        "times",
      );
    }
  });

  it("keeps reads from different surfaces separate so their From label stays true", async () => {
    renderAt("/activity", {
      events: {
        watchEvents: feedOf(
          snapshot(
            [Surface.PANEL, Surface.CLI].map((surface, i) =>
              auditEvent({
                id: `evt_read_${i}`,
                action: "file.read",
                surface,
                time: timestampFromDate(new Date(Date.now() - i * 60_000)),
                subject: { id: "srv_1", name: "hz-1", path: "/etc/os-release" },
              }),
            ),
          ),
        ),
        listEvents: () => ({}),
      },
    });
    const rows = await screen.findAllByRole("row", { name: /Read \/etc\/os-release on hz-1/ });
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("From the panel");
    expect(rows[1]).toHaveTextContent("From the CLI");
    for (const row of rows) expect(row).not.toHaveTextContent("times");
  });

  it("shows what was read of a server and what wasn't, and leads to the file", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchEventsResponse>();
    const on = { id: "srv_1", name: "hz-1" };
    const read = auditEvent({
      id: "evt_read",
      action: "file.read",
      time: timestampFromDate(new Date(Date.now() - HOUR)),
      subject: { ...on, path: "/etc/nginx/nginx.conf" },
    });
    const refused = auditEvent({
      id: "evt_refuse",
      action: "file.refuse",
      time: timestampFromDate(new Date(Date.now() - 2 * HOUR)),
      subject: { ...on, path: "/root/.ssh/id_rsa" },
    });
    const failed = auditEvent({
      id: "evt_failed",
      action: "file.save_failed",
      time: timestampFromDate(new Date(Date.now() - 3 * HOUR)),
      subject: { ...on, path: "/etc/cron.d/job" },
    });
    const saved = auditEvent({
      id: "evt_saved",
      action: "file.save",
      time: timestampFromDate(new Date(Date.now() - 4 * HOUR)),
      subject: { ...on, path: "/etc/nginx/conf.d/app.conf" },
    });
    const unknown = auditEvent({
      id: "evt_unknown",
      action: "file.save_unknown",
      time: timestampFromDate(new Date(Date.now() - 5 * HOUR)),
      subject: { ...on, path: "/etc/hosts" },
    });
    const wayIn = auditEvent({
      id: "evt_way_in",
      action: "file.save_way_back_in",
      time: timestampFromDate(new Date(Date.now() - 6 * HOUR)),
      subject: { ...on, path: "/root/.ssh/authorized_keys" },
    });
    const unconfirmed = auditEvent({
      id: "evt_unconfirmed",
      action: "file.save_unconfirmed",
      time: timestampFromDate(new Date(Date.now() - 7 * HOUR)),
      subject: { ...on, path: "/etc/crontab" },
    });
    const notApplied = auditEvent({
      id: "evt_not_applied",
      action: "change.apply_unconfirmed",
      time: timestampFromDate(new Date(Date.now() - 8 * HOUR)),
      subject: { id: "chg_1" },
    });
    watch.push(snapshot([read, refused, failed, saved, unknown, wayIn, unconfirmed, notApplied]));
    const { router } = renderActivity(watch);

    await screen.findByRole("row", { name: /Couldn't open \/root\/\.ssh\/id_rsa on hz-1/ });
    await screen.findByRole("row", { name: /Couldn't save \/etc\/cron\.d\/job on hz-1/ });
    await screen.findByRole("row", { name: /May have saved \/etc\/hosts on hz-1/ });
    await screen.findByRole("row", { name: /Asked for a passkey to save \/etc\/crontab on hz-1, and none came/ });
    await screen.findByRole("row", { name: /No passkey confirmed the plan/ });
    await screen.findByRole("row", {
      name: /Saved \/root\/\.ssh\/authorized_keys on hz-1, which can let someone back in/,
    });
    await screen.findByRole("row", { name: /Saved \/etc\/nginx\/conf\.d\/app\.conf on hz-1/ });
    await user.click(await screen.findByRole("row", { name: /Read \/etc\/nginx\/nginx\.conf on hz-1/ }));
    await user.click(await screen.findByRole("link", { name: "Open the file" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/servers/srv_1/files"));
    expect(router.state.location.search).toEqual({ file: "/etc/nginx/nginx.conf" });
  });

  it("says what was uploaded and downloaded, how large, and leads to the folder", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchEventsResponse>();
    const on = { id: "srv_1", name: "hz-1" };
    const at = (hours: number) => timestampFromDate(new Date(Date.now() - hours * HOUR));
    watch.push(
      snapshot([
        auditEvent({
          id: "evt_up",
          action: "file.upload",
          time: at(1),
          subject: { ...on, path: "/var/www/backup.sql", sizeBytes: 3n << 20n },
        }),
        auditEvent({
          id: "evt_unpacked",
          action: "file.upload",
          time: at(2),
          subject: { ...on, path: "/var/www/theme.zip", sizeBytes: 2048n, toPath: "/var/www/theme" },
        }),
        auditEvent({
          id: "evt_up_way_in",
          action: "file.upload",
          time: at(3),
          subject: { ...on, path: "/root/.ssh/authorized_keys", sizeBytes: 100n, wayBackIn: true },
        }),
        auditEvent({
          id: "evt_up_none",
          action: "file.upload_unconfirmed",
          time: at(4),
          subject: { ...on, path: "/etc/cron.d/job" },
        }),
        auditEvent({ id: "evt_up_failed", action: "file.upload_failed", time: at(5), subject: { ...on, path: "/x" } }),
        auditEvent({
          id: "evt_down",
          action: "file.download",
          time: at(6),
          subject: { ...on, path: "/var/log/syslog", sizeBytes: 1536n },
        }),
        auditEvent({ id: "evt_down_dir", action: "file.download", time: at(7), subject: { ...on, path: "/srv/site" } }),
        auditEvent({
          id: "evt_comp_start",
          action: "file.compress_started",
          time: at(8),
          subject: { ...on, path: "/var/www/site.zip" },
        }),
        auditEvent({
          id: "evt_comp",
          action: "file.compress",
          time: at(9),
          subject: { ...on, path: "/var/www/site.zip", sizeBytes: 4096n },
        }),
        auditEvent({
          id: "evt_comp_multi",
          action: "file.compress",
          time: at(10),
          subject: {
            ...on,
            path: "/var/www/bundle.zip",
            sizeBytes: 2048n,
            paths: ["/var/www/a.txt", "/var/www/b.txt"],
            pathCount: 2,
          },
        }),
        auditEvent({
          id: "evt_down_multi",
          action: "file.download",
          time: at(11),
          subject: {
            ...on,
            path: "/var/www/a.txt",
            sizeBytes: 1024n,
            paths: ["/var/www/a.txt", "/var/www/b.txt"],
            pathCount: 2,
          },
        }),
        auditEvent({
          id: "evt_ext_start",
          action: "file.extract_started",
          time: at(12),
          subject: { ...on, path: "/var/www/site.zip", toPath: "/var/www/site" },
        }),
        auditEvent({
          id: "evt_ext",
          action: "file.extract",
          time: at(13),
          subject: { ...on, path: "/var/www/site.zip", toPath: "/var/www/site" },
        }),
      ]),
    );
    const { router } = renderActivity(watch);
    await screen.findByRole("row", {
      name: /Uploaded \/var\/www\/theme\.zip to hz-1, 2 KB, and unpacked it into \/var\/www\/theme/,
    });
    await screen.findByRole("row", {
      name: /Uploaded \/root\/\.ssh\/authorized_keys to hz-1, which can let someone back in/,
    });
    await screen.findByRole("row", {
      name: /Asked for a passkey to upload \/etc\/cron\.d\/job to hz-1, and none came/,
    });
    await screen.findByRole("row", { name: /Couldn't upload \/x to hz-1/ });
    await screen.findByRole("row", { name: /Downloaded \/var\/log\/syslog from hz-1, 1\.5 KB/ });
    await screen.findByRole("row", { name: /Started compressing \/var\/www\/site\.zip on hz-1/ });
    await screen.findByRole("row", { name: /Compressed \/var\/www\/site\.zip on hz-1, 4 KB/ });
    await screen.findByRole("row", { name: /Compressed 2 items into \/var\/www\/bundle\.zip on hz-1, 2 KB/ });
    await screen.findByRole("row", { name: /Downloaded 2 items from hz-1, 1 KB/ });
    await screen.findByRole("row", { name: /Started extracting \/var\/www\/site\.zip into \/var\/www\/site on hz-1/ });
    await screen.findByRole("row", { name: /Extracted \/var\/www\/site\.zip into \/var\/www\/site on hz-1/ });
    await screen.findByRole("row", { name: /Downloaded \/srv\/site from hz-1(?!,)/ });
    await user.click(await screen.findByRole("row", { name: /Uploaded \/var\/www\/backup\.sql to hz-1, 3 MB/ }));
    await user.click(await screen.findByRole("link", { name: "Open the folder" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/servers/srv_1/files"));
    expect(router.state.location.search).toEqual({ path: "/var/www" });
  });

  it("marks a setup that wrong codes ended as worth a look", async () => {
    const watch = feed<WatchEventsResponse>();
    watch.push(
      snapshot([
        auditEvent({
          id: "evt_ended",
          action: "totp.setup_discarded",
          time: timestampFromDate(new Date(Date.now() - HOUR)),
        }),
      ]),
    );
    renderActivity(watch, {});
    const row = await screen.findByRole("row", { name: /Ended an authenticator app's setup after 5 wrong codes/ });
    expect(row.querySelector(".dw-tone-warning, [data-tone='warning']")).not.toBeNull();
  });

  it.each([
    ["passkey.add_with_recovery_code", "a recovery code"],
    ["passkey.add_with_authenticator_code", "an authenticator code"],
  ])("marks %s, a passkey added after %s, as worth a look", async (action, code) => {
    const watch = feed<WatchEventsResponse>();
    const added = auditEvent({
      id: "evt_recovered",
      action,
      time: timestampFromDate(new Date(Date.now() - HOUR)),
      subject: { id: "pky_new", name: "Unknown laptop" },
    });
    watch.push(snapshot([added]));
    renderActivity(watch, {});
    const row = await screen.findByRole("row", {
      name: new RegExp(`Added the passkey Unknown laptop after signing in with ${code}`),
    });
    expect(row.querySelector(".dw-tone-warning, [data-tone='warning']")).not.toBeNull();
  });

  it("says what became of a backup's copy in words of its own", async () => {
    const said = (action: string, id: string, error = "") =>
      auditEvent({
        id,
        kind: EventKind.BACKUP,
        action,
        time: timestampFromDate(new Date(Date.now() - HOUR)),
        subject: { id: "vol_1", name: "orders" },
        backup: { id: "bkp_1", volume: "orders", serverName: "hz-1", destination: "r2", error },
      });
    const watch = feed<WatchEventsResponse>();
    watch.push(
      snapshot([
        said("backup.fetch_failed", "evt_1", "AccessDenied"),
        said("backup.server_copy_removed", "evt_2"),
        said("backup.copy_kept", "evt_3", "AccessDenied"),
      ]),
    );
    renderActivity(watch);
    expect(await screen.findByRole("row", { name: /A backup of orders couldn't be fetched from r2/ })).toBeVisible();
    expect(
      screen.getByRole("row", { name: /Removed a backup of orders from its server, and kept it on r2/ }),
    ).toBeVisible();
    expect(screen.getByRole("row", { name: /r2 kept a backup of orders that was to go/ })).toBeVisible();
  });

  it("says what a push came to, by the hook it came through, and a push it refused", async () => {
    const pushed = (id: string, outcome: GitHookOutcome) =>
      auditEvent({
        id,
        kind: EventKind.PUSH,
        action: "git_hook.push",
        time: timestampFromDate(new Date(Date.now() - HOUR)),
        actor: { kind: ActorKind.HOOK, id: "ghk_1", name: "Deploy on push for storefront" },
        surface: Surface.PUSH,
        subject: { id: "svc_1", name: "storefront" },
        push: {
          hookId: "ghk_1",
          delivery: {
            deliveryId: id,
            ref: "refs/heads/main",
            commit: "8be41d2c3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c",
            outcome,
          },
        },
      });
    // A delivery whose secret didn't match is on Activity too, as the app's.
    const refused = auditEvent({
      id: "evt_3",
      kind: EventKind.ACCESS,
      action: "git_hook.refused",
      time: timestampFromDate(new Date(Date.now() - HOUR)),
      actor: { kind: ActorKind.HOOK, id: "ghk_1", name: "Deploy on push for storefront" },
      surface: Surface.PUSH,
      subject: { id: "svc_1", name: "storefront" },
    });
    const watch = feed<WatchEventsResponse>();
    watch.push(
      snapshot([pushed("evt_1", GitHookOutcome.DEPLOYING), pushed("evt_2", GitHookOutcome.NEEDS_PERSON), refused]),
    );
    renderActivity(watch);
    const forged = await screen.findByRole("row", { name: /Refused a push to storefront whose secret didn't match/ });
    expect(forged.querySelector(".dw-tone-warning, [data-tone='warning']")).not.toBeNull();
    expect(
      await screen.findByRole("row", { name: /A push to main started a deploy of 8be41d2 to storefront/ }),
    ).toBeVisible();
    const waits = screen.getByRole("row", {
      name: /A push to main planned 8be41d2 for storefront, which waits for a person to apply it/,
    });
    expect(waits.querySelector(".dw-tone-warning, [data-tone='warning']")).not.toBeNull();
  });

  it("shows a backup that failed as worth a look, and says why", async () => {
    const user = userEvent.setup();
    const failed = auditEvent({
      id: "evt_backup",
      kind: EventKind.BACKUP,
      action: "backup.failed",
      time: timestampFromDate(new Date(Date.now() - HOUR)),
      subject: { id: "vol_1", name: "orders" },
      backup: {
        id: "bkp_1",
        volume: "orders",
        serverName: "hz-1",
        error: "The disk is full. Free some space, then try again.",
      },
    });
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([failed]));
    renderActivity(watch);
    const row = await screen.findByRole("row", { name: /The backup of orders failed/ });
    await user.click(row);
    expect(await screen.findByText("The disk is full. Free some space, then try again.")).toBeVisible();
    expect(screen.getByText("hz-1")).toBeVisible();
  });

  it("filters by kind and actor, in its address, reading each filter's own page", async () => {
    const user = userEvent.setup();
    const pages: ListEventsRequest[] = [];
    const { router } = renderAt("/activity", {
      events: {
        async *watchEvents(_req, ctx) {
          yield snapshot([shopEvent, signIn]);
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve));
        },
        listEvents: (req) => {
          pages.push(req);
          return { events: req.kinds.length > 0 ? [shopEvent] : [shopEvent, signIn] };
        },
      },
    });
    await screen.findByRole("row", { name: /Signed in/ });

    await user.click(screen.getByRole("radio", { name: "Changes" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ kind: "changes" }));
    await waitFor(() => expect(pages.at(-1)?.kinds).toEqual([EventKind.CHANGE]));
    await waitFor(() => expect(screen.queryByRole("row", { name: /Signed in/ })).toBeNull());

    await user.selectOptions(screen.getByRole("combobox", { name: "Actor" }), "usr_1");
    await waitFor(() => expect(pages.at(-1)?.actorId).toBe("usr_1"));
    await user.selectOptions(screen.getByRole("combobox", { name: "Actor" }), "dockwell");
    await waitFor(() => expect(pages.at(-1)?.actorKind).toBe(ActorKind.DOCKWELL));
    expect(pages.at(-1)?.actorId).toBe("");
  });

  it("narrows to a server from its address, and clears it", async () => {
    const user = userEvent.setup();
    const pages: ListEventsRequest[] = [];
    const { router } = renderAt("/activity?server=srv_1", {
      events: {
        async *watchEvents(_req, ctx) {
          yield snapshot([joined, signIn]);
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve));
        },
        listEvents: (req) => {
          pages.push(req);
          return { events: [joined] };
        },
      },
    });
    await screen.findByRole("row", { name: /hz-1 joined/ });
    expect(pages[0]?.serverId).toBe("srv_1");
    expect(screen.queryByRole("row", { name: /Signed in/ })).toBeNull();
    expect(screen.getByText("hz-1", { selector: ".dw-tag-value" })).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Remove the server filter" }));
    await waitFor(() => expect(router.state.location.search).toEqual({}));
    // Without a filter, the timeline is the tab's own stream again, every event of it.
    expect(await screen.findByRole("row", { name: /Signed in/ })).toBeVisible();
  });

  // An incident's cut list links here, narrowed to its app and its time (#979).
  it("narrows to a time from its address, says it, and clears it", async () => {
    const user = userEvent.setup();
    const pages: ListEventsRequest[] = [];
    const counts: CountEventsRequest[] = [];
    const from = new Date(2026, 11, 3, 12, 1).getTime();
    const to = new Date(2026, 11, 3, 12, 44).getTime();
    const { router } = renderAt(`/activity?server=srv_1&from=${from}&to=${to}`, {
      events: {
        async *watchEvents(_req, ctx) {
          yield snapshot([joined, signIn]);
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve));
        },
        listEvents: (req) => {
          pages.push(req);
          return { events: [joined] };
        },
        countEvents: (req) => {
          counts.push(req);
          return {};
        },
      },
    });
    await screen.findByRole("row", { name: /hz-1 joined/ });
    expect(pages[0]?.since && timestampMs(pages[0].since)).toBe(from);
    expect(pages[0]?.until && timestampMs(pages[0].until)).toBe(to);
    await waitFor(() => expect(counts.at(-1)?.since && timestampMs(counts.at(-1)?.since as Timestamp)).toBe(from));
    expect(screen.getByText(/^3 Dec 2026, 12:01 to 12:44$/, { selector: ".dw-tag-value" })).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Remove the time filter" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ server: "srv_1" }));
    await waitFor(() => expect(pages.at(-1)?.since).toBeUndefined());
  });

  it("leaves out a time range that ends before it starts", async () => {
    const pages: ListEventsRequest[] = [];
    renderAt("/activity?server=srv_1&from=2000&to=1000", {
      events: {
        async *watchEvents(_req, ctx) {
          yield snapshot([joined]);
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve));
        },
        listEvents: (req) => {
          pages.push(req);
          return { events: [joined] };
        },
      },
    });
    await screen.findByRole("row", { name: /hz-1 joined/ });
    expect(pages[0]?.since).toBeUndefined();
    expect(pages[0]?.until).toBeUndefined();
    expect(screen.queryByRole("button", { name: "Remove the time filter" })).toBeNull();
  });

  it("clears filters that leave nothing in a press, from where it says so", async () => {
    const user = userEvent.setup();
    const { router } = renderAt("/activity?server=srv_1&kind=backups", {
      events: {
        async *watchEvents(_req, ctx) {
          yield snapshot([joined, signIn]);
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve));
        },
        listEvents: () => ({ events: [] }),
      },
    });
    expect(await screen.findByText("Nothing matches these filters")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Clear filters" }));
    await waitFor(() => expect(router.state.location.search).toEqual({}));
    expect(await screen.findByRole("row", { name: /Signed in/ })).toBeVisible();
  });

  it("shows a calm empty state without Clear filters on an empty tab with no extra filter (E4)", async () => {
    renderAt("/activity?kind=health", {
      events: {
        async *watchEvents(_req, ctx) {
          yield snapshot([]);
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve));
        },
        listEvents: () => ({ events: [] }),
      },
    });
    expect(await screen.findByText("No health changes yet")).toBeVisible();
    expect(screen.queryByText(/Nothing matches these filters/)).toBeNull();
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();
  });

  it("shows earlier events from the page after the snapshot", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([shopEvent], "page-2"));
    const pages: ListEventsRequest[] = [];
    renderActivity(watch, {
      events: {
        listEvents: (req) => {
          pages.push(req);
          return { events: [token] };
        },
      },
    });
    await user.click(await screen.findByRole("button", { name: "Show earlier events" }));
    expect(await screen.findByRole("row", { name: /Created the API token/ })).toBeVisible();
    expect(pages).toEqual([expect.objectContaining({ pageToken: "page-2" })]);
    expect(screen.queryByRole("button", { name: "Show earlier events" })).toBeNull();
  });

  it("leaves out an earlier page asked for under the filter before", async () => {
    const user = userEvent.setup();
    let answer: () => void = () => {};
    renderAt("/activity", {
      events: {
        async *watchEvents(_req, ctx) {
          yield snapshot([shopEvent], "page-2");
          await untilAborted(ctx.signal);
        },
        listEvents: async (req) => {
          if (req.pageToken === "page-2") await new Promise<void>((resolve) => (answer = resolve));
          // The changes' own first page.
          if (req.pageToken === "" && req.kinds.length > 0) return { events: [shopEvent], nextPageToken: "changes-2" };
          return { events: req.pageToken === "page-2" ? [token] : [], nextPageToken: "" };
        },
      },
    });
    await user.click(await screen.findByRole("button", { name: "Show earlier events" }));
    await user.click(screen.getByRole("radio", { name: "Changes" }));
    await screen.findByRole("row", { name: /Create the project shop/ });
    // The page for every kind arrives once the list shows only changes.
    act(() => answer());
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByRole("row", { name: /Created the API token/ })).toBeNull();
    // The changes carry on from their own snapshot.
    expect(screen.getByRole("button", { name: "Show earlier events" })).toBeEnabled();
  });

  it("keeps the earlier pages it loaded across a reconnect, and pages on below them", async () => {
    vi.spyOn(Math, "random").mockReturnValue(0);
    const user = userEvent.setup();
    const first = feed<WatchEventsResponse>();
    const second = feed<WatchEventsResponse>();
    first.push(snapshot([shopEvent], "page-2"));
    const watches = [first, second];
    const pages: string[] = [];
    renderAt("/activity", {
      events: {
        // The shell's own watch of changes, a page of one, keeps out of the timeline's turn.
        watchEvents: (req, ctx) =>
          req.pageSize === 1 ? quietWatch(req, ctx) : (watches.shift() ?? second).stream(req, ctx),
        listEvents: (req) => {
          pages.push(req.pageToken);
          return req.pageToken === "page-2" ? { events: [token], nextPageToken: "page-3" } : { events: [] };
        },
      },
    });
    await user.click(await screen.findByRole("button", { name: "Show earlier events" }));
    await screen.findByRole("row", { name: /Created the API token/ });

    // The watch drops, and its new snapshot reaches back to what was shown.
    const newer = auditEvent({ id: "evt_new", action: "auth.sign_in" });
    second.push(snapshot([newer, shopEvent], "page-2-again"));
    act(() => first.fail(new ConnectError("the control plane restarted", Code.Unavailable)));
    await waitFor(() => expect(screen.getAllByRole("row", { name: /Signed in/ })).toHaveLength(1), { timeout: 3000 });
    expect(screen.getByRole("row", { name: /Created the API token/ })).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Show earlier events" }));
    await waitFor(() => expect(pages).toEqual(["page-2", "page-3"]));
  });

  it("says a plan waits for an admin, or for your approval, as the API says for whoever reads it", async () => {
    // An admin reads that applying it approves it, however it was planned, a token's included.
    const approving = moved(webPlanned(), { protected: true, approves: true });
    const { unmount } = renderAt("/activity", { events: { watchEvents: feedOf(snapshot([changeEvent(approving)])) } });
    expect(await screen.findByRole("row", { name: /Update web/ })).toHaveTextContent("Waits for your approval");
    unmount();
    // Someone below an admin reads that it waits, for whatever reason the API gives.
    const waiting = moved(webPlanned(), {
      waits: "As web reaches the server path /srv/shared, an admin or the owner applies this",
    });
    const second = renderAt("/activity", {
      events: { watchEvents: feedOf(snapshot([changeEvent(waiting)])) },
      auth: { getAuthState: () => authState({ user: { ...signedIn, role: Role.DEVELOPER } }) },
    });
    const row = await screen.findByRole("row", { name: /Update web/ });
    expect(row).toHaveTextContent("Waits for an admin");
    expect(row).not.toHaveTextContent("Waits for your approval");
    second.unmount();
    // Their own plan, or one in an open environment, says neither.
    renderAt("/activity", {
      events: { watchEvents: feedOf(snapshot([changeEvent(moved(webPlanned(), { protected: true }))])) },
    });
    const plain = await screen.findByRole("row", { name: /Update web/ });
    expect(plain).not.toHaveTextContent("Waits for");
  });

  it("links a failed deploy to the logs of what it deployed", async () => {
    const planned = webPlanned();
    const service = planned.plan?.resources[0];
    if (service?.resource) service.resource.kind = "service";
    const failedChange = moved(applied(planned, new Date(Date.now() - 60_000)), {
      state: ChangeState.FAILED,
      error: "web didn't start",
    });
    const { router } = renderAt(`/activity?event=${failedChange.id}`, {
      events: { watchEvents: feedOf(snapshot([changeEvent(failedChange)])) },
      changes: { getChange: () => ({ change: failedChange }) },
      logs: {
        listLogSources: () => ({ sources: [{ id: "aaaaaaaaaaaa", changeId: failedChange.id }] }),
        watchLogs: quietLogs,
      },
    });
    const link = await screen.findByRole("link", { name: "Read this deployment's logs" });
    expect(link).toHaveAttribute("href", `/apps/${service?.id}/logs?change=${failedChange.id}`);
    await userEvent.setup().click(link);
    await waitFor(() => expect(router.state.location.pathname).toBe(`/apps/${service?.id}/logs`));
  });

  it("links a deploy that went well to the logs of what it started too, as Logs for r57 does", async () => {
    const planned = webPlanned();
    const service = planned.plan?.resources[0];
    if (service?.resource) service.resource.kind = "service";
    const done = applied(planned, new Date(Date.now() - 60_000));
    renderAt(`/activity?event=${done.id}`, {
      events: { watchEvents: feedOf(snapshot([changeEvent(done)])) },
      changes: { getChange: () => ({ change: done }) },
      logs: {
        listLogSources: () => ({ sources: [{ id: "aaaaaaaaaaaa", changeId: done.id }] }),
        watchLogs: quietLogs,
      },
    });
    const link = await screen.findByRole("link", { name: "Read this deployment's logs" });
    expect(link).toHaveAttribute("href", `/apps/${service?.id}/logs?change=${done.id}`);
  });

  it("finds a deploy's logs when it finishes after being selected before its container existed", async () => {
    const planned = webPlanned();
    const service = planned.plan?.resources[0];
    if (service?.resource) service.resource.kind = "service";
    const done = applied(planned, new Date(Date.now() - 60_000));
    const running = moved(done, { state: ChangeState.APPLYING });
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([changeEvent(running)]));
    let hasContainer = false;
    const listLogSources = vi.fn(() => ({
      sources: hasContainer ? [{ id: "aaaaaaaaaaaa", changeId: done.id }] : [],
    }));
    renderAt(
      `/activity?event=${running.id}`,
      {
        events: { watchEvents: watch.stream },
        changes: { getChange: () => ({ change: hasContainer ? done : running }) },
        logs: { listLogSources, watchLogs: quietLogs },
      },
      // Match the real panel: the empty answer is fresh for thirty seconds.
      { staleTime: 30_000 },
    );
    await waitFor(() => expect(listLogSources).toHaveBeenCalledTimes(1));
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect(screen.queryByRole("link", { name: "Read this deployment's logs" })).toBeNull();
    hasContainer = true;
    act(() => watch.push(since([changeEvent(done)])));
    const link = await screen.findByRole("link", { name: "Read this deployment's logs" });
    expect(link).toHaveAttribute("href", `/apps/${service?.id}/logs?change=${done.id}`);
    expect(listLogSources).toHaveBeenCalledTimes(2);
  });

  it("offers no logs of a deploy that never made a container", async () => {
    const planned = webPlanned();
    const service = planned.plan?.resources[0];
    if (service?.resource) service.resource.kind = "service";
    const failedChange = moved(applied(planned, new Date(Date.now() - 60_000)), {
      state: ChangeState.FAILED,
      error: "web didn't start",
    });
    const listLogSources = vi.fn(() => ({ sources: [{ id: "aaaaaaaaaaaa", changeId: "chg_another" }] }));
    renderAt(`/activity?event=${failedChange.id}`, {
      events: { watchEvents: feedOf(snapshot([changeEvent(failedChange)])) },
      changes: { getChange: () => ({ change: failedChange }) },
      logs: { listLogSources, watchLogs: quietLogs },
    });
    await waitFor(() => expect(listLogSources).toHaveBeenCalled());
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect(screen.queryByRole("link", { name: "Read this deployment's logs" })).toBeNull();
  });

  it("offers no logs of a deploy whose server went away", async () => {
    const planned = webPlanned();
    const service = planned.plan?.resources[0];
    if (service?.resource) service.resource.kind = "service";
    const failedChange = moved(applied(planned, new Date(Date.now() - 60_000)), {
      state: ChangeState.FAILED,
      error: "hz-1 went offline during this step.",
      steps: [create(StepProgressSchema, { state: StepState.FAILED, lost: true })],
    });
    const getChange = vi.fn(() => ({ change: failedChange }));
    renderAt(`/activity?event=${failedChange.id}`, {
      events: { watchEvents: feedOf(snapshot([changeEvent(failedChange)])) },
      changes: { getChange },
      logs: {
        listLogSources: () => ({ sources: [{ id: "aaaaaaaaaaaa", changeId: failedChange.id }] }),
        watchLogs: quietLogs,
      },
    });
    await waitFor(() => expect(getChange).toHaveBeenCalled());
    await act(() => new Promise((resolve) => setTimeout(resolve, 100)));
    expect(screen.queryByRole("link", { name: "Read this deployment's logs" })).toBeNull();
  });

  it("still offers them while a server can't say", async () => {
    const planned = webPlanned();
    const service = planned.plan?.resources[0];
    if (service?.resource) service.resource.kind = "service";
    const failedChange = moved(applied(planned, new Date(Date.now() - 60_000)), { state: ChangeState.FAILED });
    renderAt(`/activity?event=${failedChange.id}`, {
      events: { watchEvents: feedOf(snapshot([changeEvent(failedChange)])) },
      changes: { getChange: () => ({ change: failedChange }) },
      logs: {
        listLogSources: () => ({ servers: [{ serverId: "srv_1", serverName: "hz-1", message: "no agent" }] }),
        watchLogs: quietLogs,
      },
    });
    expect(await screen.findByRole("link", { name: "Read this deployment's logs" })).toBeVisible();
  });

  it("counts only the steps that ran to the end", async () => {
    const watch = feed<WatchEventsResponse>();
    const steps = [StepState.DONE, StepState.FAILED, StepState.SKIPPED].map((state, i) =>
      create(StepProgressSchema, {
        serverId: "srv_1",
        resourceId: `res_${i}`,
        state,
        finishTime: timestampFromDate(new Date()),
      }),
    );
    watch.push(snapshot([changeEvent(moved(shopPlanned(), { state: ChangeState.APPLYING, steps }))]));
    renderActivity(watch);
    expect(await screen.findByRole("row", { name: /Create the project shop/ })).toHaveTextContent("1 of 3 steps done");
  });

  it("names the resource it narrows to, asking only for its kind", async () => {
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([shopEvent]));
    const kinds: string[] = [];
    renderActivity(
      watch,
      {
        resources: {
          listResources: (req) => {
            kinds.push(req.kind);
            return {
              resources: [create(ResourceSchema, { id: "prj_shop", resource: { kind: "project", name: "shop" } })],
            };
          },
        },
      },
      "/activity?resource=prj_shop",
    );
    expect(await screen.findByText("shop", { selector: ".dw-tag-value" })).toBeVisible();
    // Its own read is the project's alone; the environments are the shell's, which reads where
    // each is to know what its reader may do there (ADR 0059).
    expect(kinds.filter((kind) => kind !== "environment")).toEqual(["project"]);
  });

  it("opens a change's own page, /changes/<id>, over Activity, to review and apply it", async () => {
    const user = userEvent.setup();
    // Proposed by the CLI's local access, which sends a person here for a destructive plan.
    const destructive = moved(webPlanned(), {
      proposedBy: create(ActorSchema, {
        kind: ActorKind.TOKEN,
        id: "tok_local",
        name: "Local access on hz-1, read-write",
      }),
      proposedVia: Surface.CLI,
    });
    if (destructive.plan) destructive.plan.destructive = true;
    const applying = moved(destructive, { state: ChangeState.APPLYING, appliedBy: mira, appliedVia: Surface.PANEL });
    // The tab's one watch starts from the change as it stands, and says so when it moves on.
    let now = destructive;
    let moved_on = () => {};
    const movedOn = new Promise<void>((resolve) => (moved_on = resolve));
    const applies: string[] = [];
    const { router } = renderAt("/changes/chg_web", {
      events: {
        async *watchEvents(_req, ctx) {
          yield snapshot([changeEvent(now)]);
          await movedOn;
          yield since([changeEvent(now)]);
          await untilAborted(ctx.signal);
        },
      },
      changes: {
        getChange: () => ({ change: now }),
        watchChange: feed<WatchChangeResponse>().stream,
        applyChange: (req) => {
          applies.push(req.fingerprint);
          now = applying;
          moved_on();
          return { change: applying };
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const apply = await within(sheet).findByRole("button", { name: /Apply plan/ });
    expect(apply).toBeDisabled();
    await user.type(within(sheet).getByLabelText("Type a1b2c3d4 to apply it"), "a1b2c3d4");
    await user.click(apply);
    await waitFor(() => expect(applies).toEqual(["a1b2c3d4e5f60718293a4b5c6d7e8f90"]));
    expect(screen.getByRole("link", { name: "Activity" })).toHaveAttribute("aria-current", "page");

    const sheetApplying = await screen.findByRole("dialog", { name: "Applying" });
    await user.click(within(sheetApplying).getAllByRole("button", { name: "Close" }).at(-1) as HTMLElement);
    await waitFor(() => expect(router.state.location.pathname).toBe("/activity"));
    expect(router.state.location.search).toEqual({ event: "chg_web" });
    // Beside the list, the change names who applied it and from where, and
    // the CLI's token that proposed it.
    const detail = await screen.findByRole("region", { name: "Update web" });
    await waitFor(() => expect(detail).toHaveTextContent("Mira Chen"));
    expect(detail).toHaveTextContent("The panel");
    expect(detail).toHaveTextContent("Proposed byLocal access on hz-1, read-writeAPI token · From the CLI");
  });

  it("says when nothing has happened", async () => {
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([]));
    renderActivity(watch);
    expect(await screen.findByText("Nothing here yet")).toBeVisible();
    expect(screen.getByText("Changes, servers joining and sign-ins show up here as they happen.")).toBeVisible();
  });

  it("is a line of time on a phone, where a change opens its plan and undo is one tap", async () => {
    onPhone();
    const user = userEvent.setup();
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([shopEvent, signIn]));
    const undos: string[] = [];
    renderActivity(watch, {
      changes: {
        getChange: () => ({ change: shop }),
        undoChange: (req) => {
          undos.push(req.id);
          throw new Error("not this time");
        },
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });
    const today = await screen.findByRole("region", { name: "Today" });
    expect(within(today).queryByRole("table")).toBeNull();
    const items = within(today).getAllByRole("listitem");
    expect(items[0]).toHaveTextContent("Create the project shop");
    expect(items[0]).toHaveTextContent("Mira Chen2 to create");
    await expectAccessible(document.body);

    await user.click(within(items[0] as HTMLElement).getByRole("button", { name: "Undo" }));
    await waitFor(() => expect(undos).toEqual(["chg_shop"]));
    const failed = await screen.findByRole("dialog", { name: "The plan didn't work" });
    await user.click(within(failed).getAllByRole("button", { name: "Close" }).at(-1) as HTMLElement);

    await user.click(within(items[0] as HTMLElement).getByRole("button", { name: "Create the project shop" }));
    expect(await screen.findByRole("dialog", { name: "Applied" })).toBeVisible();
  });

  it("reads in Chinese", async () => {
    await activateLocale("zh-CN");
    const watch = feed<WatchEventsResponse>();
    watch.push(snapshot([shopEvent, signIn]));
    renderActivity(watch);
    expect(await screen.findByRole("heading", { level: 1, name: "动态" })).toBeVisible();
    expect(await screen.findByRole("region", { name: "今天" })).toBeVisible();
    expect(screen.getByRole("row", { name: /登录了/ })).toHaveTextContent("来自面板");
    // A change's title made from a template is in the reader's words, wherever it was planned (#1049's review, M1).
    expect(screen.getByRole("row", { name: /创建项目 shop/ })).toHaveTextContent("2 项创建");
    expect(screen.getByRole("radiogroup", { name: "事件类型" })).toBeVisible();
  });
});

describe("Activity's restarts", () => {
  it("counts them in Chinese in the plan's words", async () => {
    await activateLocale("zh-CN");
    try {
      const restart = applied(shopPlanned(), new Date(Date.now() - 2 * 60_000));
      restart.id = "chg_restart";
      // Its plan names shop, so the panel knows the name its title has (#1049's re-check, N4).
      restart.summary = "Restart shop";
      restart.restart = true;
      if (restart.plan?.summary) {
        restart.plan.summary.create = 0;
        restart.plan.summary.replace = 1;
      }
      renderAt("/activity", {
        events: { watchEvents: feedOf(snapshot([changeEvent(restart)])), listEvents: () => ({}) },
      });
      expect(await screen.findByRole("row", { name: /重启 shop/ })).toHaveTextContent("1 项待重启");
    } finally {
      await activateLocale("en");
    }
  });

  it("counts what a restart replaces as restarted, not replaced", async () => {
    const restart = applied(shopPlanned(), new Date(Date.now() - 2 * 60_000));
    restart.id = "chg_restart";
    restart.summary = "Restart web";
    restart.restart = true;
    if (restart.plan?.summary) {
      restart.plan.summary.create = 0;
      restart.plan.summary.replace = 1;
    }
    renderAt("/activity", {
      events: { watchEvents: feedOf(snapshot([changeEvent(restart)])), listEvents: () => ({}) },
    });
    const row = await screen.findByRole("row", { name: /Restart web/ });
    expect(row).toHaveTextContent("1 to restart");
    expect(row).not.toHaveTextContent("to replace");
  });
});

describe("Activity's health", () => {
  const health = (id: string, state: HealthState, flips = 0, sinceMs?: number) =>
    auditEvent({
      id,
      kind: EventKind.HEALTH,
      action: "service.health",
      time: timestampFromDate(new Date(Date.now() - HOUR)),
      subject: { id: "svc_web", name: "web" },
      health: {
        serverId: "srv_1",
        serverName: "hz-1",
        state,
        previous: HealthState.HEALTHY,
        flips,
        output: "GET / answered 503",
        ...(sinceMs === undefined ? {} : { since: timestampFromDate(new Date(Date.now() - HOUR - sinceMs)) }),
      },
    });

  it.each([
    [HealthState.UNHEALTHY, "web turned unhealthy on hz-1", "Unhealthy"],
    [HealthState.NOT_RUNNING, "web stopped running on hz-1", "Not running"],
    [HealthState.PAUSED, "web was paused on hz-1", "Paused"],
    [HealthState.HEALTHY, "web is healthy again on hz-1", "Healthy"],
    [HealthState.NO_CHECK, "web is running again on hz-1", "Running"],
  ])("says what happened, in words of its own, for state %s", async (state, title, word) => {
    const { container } = renderAt("/activity", {
      events: { watchEvents: feedOf(snapshot([health("evt_1", state)])), listEvents: () => ({}) },
    });
    const row = await screen.findByRole("row", { name: new RegExp(title) });
    expect(row).toHaveTextContent(word);
    // Its word is the state, which a screen reader hears alone: not "Stopped: Paused".
    expect(row.querySelector(".dw-tl-meta .dw-sr")).toBeNull();
    await expectAccessible(container);
  });

  it("names the app and the server in its facts, each a link to its page", async () => {
    const user = userEvent.setup();
    renderAt("/activity", {
      events: { watchEvents: feedOf(snapshot([health("evt_1", HealthState.UNHEALTHY)])), listEvents: () => ({}) },
    });
    await user.click(await screen.findByRole("row", { name: /web turned unhealthy on hz-1/ }));
    const detail = await screen.findByRole("region", { name: /web turned unhealthy on hz-1/ });
    expect(within(detail).getByRole("link", { name: "hz-1" })).toHaveAttribute("href", "/servers/srv_1");
    expect(within(detail).getByRole("link", { name: "web" })).toHaveAttribute("href", "/apps/svc_web");
    expectNamesLinked(detail.querySelector("dl") as HTMLElement, ["hz-1", "web"]);
  });

  it("marks a pause as its state is, grey, and what went wrong in its tone", async () => {
    renderAt("/activity", {
      events: {
        watchEvents: feedOf(snapshot([health("evt_1", HealthState.PAUSED), health("evt_2", HealthState.NOT_RUNNING)])),
        listEvents: () => ({}),
      },
    });
    const paused = await screen.findByRole("row", { name: /web was paused/ });
    expect(paused.querySelector(".activity-mark")).not.toHaveClass("dw-tone-warning");
    expect(paused.querySelector(".dw-status")).toHaveClass("dw-tone-idle");
    const down = screen.getByRole("row", { name: /web stopped running/ });
    expect(down.querySelector(".activity-mark")).toHaveClass("dw-tone-critical");
  });

  it("is dated when it happened, which the server tells once it has lasted", async () => {
    renderAt("/activity", {
      events: {
        watchEvents: feedOf(snapshot([health("evt_1", HealthState.NOT_RUNNING, 0, 2 * HOUR)])),
        listEvents: () => ({}),
      },
    });
    const row = await screen.findByRole("row", { name: /web stopped running/ });
    // Two hours before it was told, an hour ago: a server tells within 35 s, so only a test is this far off.
    expect(row).toHaveTextContent("3 h ago");
  });

  it("is one line for a flapping app, saying how often it changed, and over how long", async () => {
    renderAt("/activity", {
      events: {
        watchEvents: feedOf(snapshot([health("evt_1", HealthState.UNHEALTHY, 12, 40 * 60_000)])),
        listEvents: () => ({}),
      },
    });
    const rows = await screen.findAllByRole("row", { name: /web keeps changing on hz-1/ });
    expect(rows).toHaveLength(1);
    expect(rows[0]).toHaveTextContent("It changed 12 times in 40 min.");
    expect(rows[0]).not.toHaveTextContent("since the last of these");
    // Its time is the last it was told, as it goes on.
    expect(rows[0]).toHaveTextContent("1 h ago");
    await expectAccessible(document.body);
  });

  it("reads in Chinese as the plan does, with no space before what ends the phrase", async () => {
    await activateLocale("zh-CN");
    try {
      renderAt("/activity", {
        events: {
          watchEvents: feedOf(snapshot([health("evt_1", HealthState.UNHEALTHY, 12, 54_000)])),
          listEvents: () => ({}),
        },
      });
      const row = (await screen.findAllByRole("row")).find((r) => r.textContent?.includes("次"));
      expect(row).toHaveTextContent("54 秒内变化了 12 次");
    } finally {
      await activateLocale("en");
    }
  });

  it("says what an event from before the server said since when counted", async () => {
    renderAt("/activity", {
      events: { watchEvents: feedOf(snapshot([health("evt_1", HealthState.UNHEALTHY, 12)])), listEvents: () => ({}) },
    });
    const row = await screen.findByRole("row", { name: /web turned unhealthy/ });
    expect(row).toHaveTextContent("It changed 12 more times since the last of these.");
  });

  it("filters to health, and asks for it", async () => {
    const asked: ListEventsRequest[] = [];
    const user = userEvent.setup();
    renderAt("/activity", {
      events: {
        watchEvents: async function* (_req: WatchEventsRequest, ctx: { signal: AbortSignal }) {
          yield snapshot([]);
          await untilAborted(ctx.signal);
        },
        listEvents: (req) => {
          asked.push(req);
          return {};
        },
      },
    });
    await user.click(await screen.findByRole("radio", { name: "Health" }));
    await waitFor(() => expect(asked.at(-1)?.kinds).toEqual([EventKind.HEALTH]));
  });

  it("says what its check said beside the event, and goes to the app", async () => {
    const user = userEvent.setup();
    renderAt("/activity", {
      events: { watchEvents: feedOf(snapshot([health("evt_1", HealthState.UNHEALTHY, 2)])), listEvents: () => ({}) },
    });
    await user.click(await screen.findByRole("row", { name: /web turned unhealthy/ }));
    expect(await screen.findByText("Its check said")).toBeVisible();
    expect(screen.getAllByText("GET / answered 503").length).toBeGreaterThan(0);
    expect(screen.getByRole("link", { name: "Open the app" })).toHaveAttribute("href", "/apps/svc_web");
  });

  it("says what alerts fired and resolved, and what a person muted, and filters to them", async () => {
    const asked: ListEventsRequest[] = [];
    const user = userEvent.setup();
    const fired = auditEvent({
      id: "evt_fired",
      kind: EventKind.ALERT,
      action: "alert.firing",
      time: timestampFromDate(new Date(Date.now() - 10 * 60_000)),
      actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
      surface: Surface.AUTOMATIC,
      alert: {
        id: "alt_1",
        rule: "server-unreachable",
        title: "hz-1 can't be reached",
        severity: AlertRule_Severity.CRITICAL,
        serverName: "hz-1",
        detail: "Dockwell hasn't heard from its agent since 14:02 UTC.",
      },
    });
    const resolved = auditEvent({
      id: "evt_resolved",
      kind: EventKind.ALERT,
      action: "alert.resolved",
      time: timestampFromDate(new Date(Date.now() - 5 * 60_000)),
      actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
      surface: Surface.AUTOMATIC,
      alert: { id: "alt_1", rule: "server-unreachable", title: "hz-1 can't be reached" },
    });
    const mute = auditEvent({
      id: "evt_mute",
      kind: EventKind.ALERT,
      action: "alert.mute",
      time: timestampFromDate(new Date(Date.now() - 7 * 60_000)),
      surface: Surface.CLI,
      subject: { id: "alr_disk" },
      alert: {
        rule: "disk-full",
        until: timestampFromDate(new Date(Date.now() + HOUR)),
        reason: "moving it to a new rack",
      },
    });
    renderAt("/activity", {
      events: {
        watchEvents: async function* (_req: WatchEventsRequest, ctx: { signal: AbortSignal }) {
          yield snapshot([resolved, mute, fired]);
          await untilAborted(ctx.signal);
        },
        listEvents: (req) => {
          asked.push(req);
          return { events: [resolved, mute, fired] };
        },
      },
    });
    expect(await screen.findByRole("row", { name: /Alert opened: hz-1 can't be reached/ })).toBeVisible();
    expect(screen.getByRole("row", { name: /Resolved: hz-1 can't be reached/ })).toBeVisible();
    expect(
      screen.getByRole("row", { name: /Muted the alert rule disk-full until.*moving it to a new rack/ }),
    ).toBeVisible();
    await user.click(screen.getByRole("row", { name: /Alert opened: hz-1 can't be reached/ }));
    expect(await screen.findByText("What it said")).toBeVisible();
    expect(screen.getByText("Dockwell hasn't heard from its agent since 14:02 UTC.")).toBeVisible();
    await user.click(screen.getByRole("row", { name: /Muted the alert rule disk-full/ }));
    expect(await screen.findByText("Why")).toBeVisible();
    expect(screen.queryByText("alr_disk")).toBeNull();
    await user.click(screen.getByRole("radio", { name: "Alerts" }));
    await waitFor(() => expect(asked.at(-1)?.kinds).toEqual([EventKind.ALERT]));
  });

  it("says who sent a test to which channel, and whether it arrived", async () => {
    const tested = auditEvent({
      id: "evt_test",
      kind: EventKind.ALERT,
      action: "alert.test",
      time: timestampFromDate(new Date(Date.now() - 60_000)),
      surface: Surface.PANEL,
      alert: { subjectName: "ops", variant: "slack", where: "hooks.slack.com", value: 1, reason: "200 OK" },
    });
    const form = auditEvent({
      id: "evt_form",
      kind: EventKind.ALERT,
      action: "alert.test",
      time: timestampFromDate(new Date(Date.now() - 2 * 60_000)),
      surface: Surface.API,
      alert: { variant: "webhook", where: "10.0.0.7:9000", reason: "connection refused" },
    });
    renderAt("/activity", {
      events: {
        watchEvents: async function* (_req: WatchEventsRequest, ctx: { signal: AbortSignal }) {
          yield snapshot([tested, form]);
          await untilAborted(ctx.signal);
        },
        listEvents: () => ({ events: [tested, form] }),
      },
    });
    expect(
      await screen.findByRole("row", { name: /Sent a test to ops \(slack, hooks\.slack\.com\), which arrived/ }),
    ).toBeVisible();
    expect(
      screen.getByRole("row", {
        name: /Sent a test to a new webhook channel at 10\.0\.0\.7:9000, which didn't arrive/,
      }),
    ).toBeVisible();
  });

  it("says an alert in the panel's language, from what it's about", async () => {
    const fired = auditEvent({
      id: "evt_down",
      kind: EventKind.ALERT,
      action: "alert.firing",
      time: timestampFromDate(new Date(Date.now() - 60_000)),
      actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
      surface: Surface.AUTOMATIC,
      alert: {
        rule: "app-down",
        title: "api fails its health check on hz-1",
        severity: AlertRule_Severity.CRITICAL,
        condition: AlertRule_Condition.SERVICE_DOWN,
        subjectName: "api",
        serverName: "hz-1",
        variant: "unhealthy",
      },
    });
    const disk = auditEvent({
      id: "evt_disk",
      kind: EventKind.ALERT,
      action: "alert.resolved",
      time: timestampFromDate(new Date(Date.now() - 30_000)),
      actor: { kind: ActorKind.DOCKWELL, name: "Dockwell" },
      surface: Surface.AUTOMATIC,
      alert: {
        rule: "disk-full",
        title: "hz-1's disk / is 93% full",
        condition: AlertRule_Condition.DISK_FULL,
        serverName: "hz-1",
        where: "/",
        value: 93,
      },
    });
    const api = {
      events: {
        watchEvents: async function* (_req: WatchEventsRequest, ctx: { signal: AbortSignal }) {
          yield snapshot([disk, fired]);
          await untilAborted(ctx.signal);
        },
        listEvents: () => ({}),
      },
    };
    const { unmount } = renderAt("/activity", api);
    expect(await screen.findByRole("row", { name: /Alert opened: api fails its health check on hz-1/ })).toBeVisible();
    expect(screen.getByRole("row", { name: /Resolved: hz-1's disk \/ is 93% full/ })).toBeVisible();
    unmount();
    await activateLocale("zh-CN");
    try {
      renderAt("/activity", api);
      expect(await screen.findByRole("row", { name: /告警触发：api 在 hz-1 上未通过健康检查/ })).toBeVisible();
      expect(screen.getByRole("row", { name: /已恢复：hz-1 的磁盘 \/ 已用 93%/ })).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });
});
