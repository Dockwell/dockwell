// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ActorKind,
  AlertDeliverySchema,
  AlertSchema,
  AlertState,
  AlertRule_Condition as Condition,
  Connection,
  AlertDeliveryOutcome_Code as DeliveryCode,
  EventKind,
  EventSchema,
  HealthState,
  IncidentLogState,
  IncidentMetricKind,
  IncidentSuspectReason,
  LogLevel,
  AlertRule_Severity as Severity,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { webPlanned } from "../../test/changes";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const NOW = Date.now();
const ago = (minutes: number) => timestampFromDate(new Date(NOW - minutes * 60_000));

/** web's check has failed for 20 minutes on hz-1, and Leo is on it. */
const down = (more: object = {}) =>
  create(AlertSchema, {
    id: "alt_1",
    ruleId: "alr_1",
    ruleName: "app-down",
    severity: Severity.CRITICAL,
    state: AlertState.FIRING,
    condition: Condition.SERVICE_DOWN,
    title: "web fails its health check on hz-1",
    detail: "Its visitors get an error there.",
    subjectId: "svc_web",
    subjectName: "web",
    serverId: "srv_1",
    serverName: "hz-1",
    variant: "unhealthy",
    openTime: ago(20),
    sentTime: ago(19),
    acknowledgeTime: ago(5),
    acknowledgedBy: { kind: ActorKind.USER, id: "usr_leo", name: "Leo Park" },
    ...more,
  });

const alertEvent = (id: string, action: string, minutes: number, alert = "alt_1") =>
  create(EventSchema, {
    id,
    action,
    kind: EventKind.ALERT,
    time: ago(minutes),
    actor: { kind: ActorKind.USER, id: "usr_leo", name: "Leo Park" },
    alert: {
      id: alert,
      rule: "app-down",
      condition: Condition.SERVICE_DOWN,
      subjectName: "web",
      serverName: "hz-1",
      variant: "unhealthy",
      severity: Severity.CRITICAL,
    },
  });

const suspect = {
  changeId: "chg_bad",
  summary: "Deploy web 1.5",
  time: ago(30),
  revision: 2n,
  actor: { kind: ActorKind.USER, id: "usr_leo", name: "Leo Park" },
};

const delivery = (about: string, minutes: number, ok = true, channel = "ops-email") =>
  create(AlertDeliverySchema, { time: ago(minutes), ok, said: ok ? "250 OK" : "no such host", about, channel });

function api(alerts: ReturnType<typeof down>[], more: Api = {}): Api {
  return {
    ...more,
    alerts: {
      getAlertIncident: ({ id }) => {
        const alert = alerts.find((a) => a.id === id);
        if (!alert) throw new ConnectError("The alert is gone", Code.NotFound);
        return {
          alert,
          serviceId: alert.condition === Condition.SERVICE_DOWN ? alert.subjectId : "",
          windowStart: ago(50),
          windowEnd: ago(10),
          changes: [suspect],
          changesApplicable: true,
          changesWhileOpen: [{ changeId: "chg_fix", summary: "Restore web", time: ago(10) }],
          serviceEnvironmentId: "env_prod",
          suspect: { change: suspect, reason: IncidentSuspectReason.LATEST_APP_CHANGE, rollbackRevision: 1n },
          metrics: [{ kind: IncidentMetricKind.CPU_PERCENT, source: "web-1", points: [{ time: ago(27), value: 41 }] }],
          logs: [
            {
              container: "web-1",
              line: { time: ago(21), text: "ERROR can't reach the database", level: LogLevel.ERROR },
            },
          ],
          logState: IncidentLogState.AVAILABLE,
          events: [alertEvent("evt_fired", "alert.firing", 20)],
        };
      },
      listAlertRules: () => ({
        rules: [{ id: "alr_1", name: "app-down", title: "App down", expression: "service.health != healthy" }],
      }),
      listAlertChannels: () => ({ channels: [] }),
      // The control plane keeps an alert's own messages, which it lists for it alone (#794).
      listAlertDeliveries: (req) => ({
        deliveries:
          req.alertId === "alt_1"
            ? [
                delivery("web fails its health check on hz-1", 19),
                delivery("web fails its health check on hz-1", 19, false, "ops-hook"),
              ]
            : [],
      }),
      ...more.alerts,
    },
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("an alert's page", () => {
  it.each([false, true])(
    "links the app and names the target of an unreachable database on desktop and phone (%s)",
    async (phone) => {
      if (phone) onPhone();
      renderAt(
        "/alerts/alt_1",
        api([
          down({
            condition: Condition.DATABASE_UNREACHABLE,
            where: "shared-db · vps-2",
            variant: "",
          }),
        ]),
      );
      expect(await screen.findByRole("link", { name: /^web$/ })).toHaveAttribute("href", "/apps/svc_web");
      expect(screen.getByText("shared-db · vps-2", { exact: false })).toBeVisible();
      expect(screen.getByRole("link", { name: "Open the app" }).querySelector("svg")).toBeNull();
      expect(screen.getByRole("link", { name: "Open private network" })).toHaveAttribute("href", "/servers");
    },
  );

  it("keeps the private network action when a database incident has no reader ID", async () => {
    renderAt("/alerts/alt_1", api([down({ condition: Condition.DATABASE_UNREACHABLE, subjectId: "" })]));
    expect(await screen.findByRole("link", { name: "Open private network" })).toBeVisible();
    expect(screen.queryByRole("link", { name: "Open the app" })).toBeNull();
  });

  it("retries the cleanup of a move whose destination is healthy", async () => {
    const retry = vi.fn(() => ({}));
    renderAt(
      "/alerts/alt_1",
      api(
        [
          down({
            condition: Condition.CHANGE_FAILED,
            variant: "fleet_move_cleanup_retry",
            subjectId: "chg_move",
            where: "the old volume is still mounted",
          }),
        ],
        { changes: { retryFleetMoveCleanup: retry } },
      ),
    );
    await userEvent.setup().click(await screen.findByRole("button", { name: "Retry cleanup" }));
    await waitFor(() =>
      expect(retry).toHaveBeenCalledWith(expect.objectContaining({ id: "chg_move" }), expect.anything()),
    );
    expect(screen.getByText("Cleanup retry requested")).toBeVisible();
  });

  it("takes an open alert from its page's head, as from its card", async () => {
    const user = userEvent.setup();
    const asked: string[] = [];
    renderAt(
      "/alerts/alt_1",
      api([down({ acknowledgeTime: undefined, acknowledgedBy: undefined })], {
        alerts: {
          acknowledgeAlert: (req: { id: string }) => {
            asked.push(req.id);
            return {};
          },
        },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Acknowledge" }));
    await waitFor(() => expect(asked).toEqual(["alt_1"]));
  });

  it("offers to take it on a phone too, under who has it, as M-Incident has it", async () => {
    onPhone();
    const asked: string[] = [];
    renderAt(
      "/alerts/alt_1",
      api([down({ acknowledgeTime: undefined, acknowledgedBy: undefined })], {
        alerts: {
          acknowledgeAlert: (req: { id: string }) => {
            asked.push(req.id);
            return {};
          },
        },
      }),
    );
    const take = await screen.findByRole("button", { name: "Acknowledge" });
    expect(take.closest(".alert-phone-acknowledge")).not.toBeNull();
    await userEvent.setup().click(take);
    await waitFor(() => expect(asked).toEqual(["alt_1"]));
  });

  it("offers to take over an alert someone else has, from its page", async () => {
    renderAt("/alerts/alt_1", api([down()]));
    expect(await screen.findByRole("button", { name: "Take over" })).toHaveAttribute(
      "title",
      "Take over from Leo Park",
    );
  });

  it("offers nothing to take on a resolved alert", async () => {
    renderAt("/alerts/alt_1", api([down({ state: AlertState.RESOLVED, resolveTime: ago(2) })]));
    await screen.findByRole("heading", { name: "What changed while it was open" });
    expect(screen.queryByRole("button", { name: "Acknowledge" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Roll back to r1" })).toBeNull();
  });

  it("says what fired, what its rule saw, who has it, and leads back", async () => {
    const { container } = renderAt("/alerts/alt_1", api([down()]));
    expect(await screen.findByRole("heading", { level: 1, name: "web fails its health check on hz-1" })).toBeVisible();
    // Above the title, apart from the rail's.
    expect(container.querySelector("a.alerts-back")).toHaveAttribute("href", "/alerts");
    const saw = screen.getByRole("region", { name: "What the rule saw" });
    // What to do is buttons, not the detail's sentence of what to check (#794).
    expect(saw).not.toHaveTextContent("Its visitors get an error there.");
    expect(within(saw).getByRole("link", { name: "Open the app" })).toHaveAttribute("href", "/apps/svc_web");
    expect(saw).toHaveTextContent("Open for20 min");
    // The rule's own words and expression, once the rules are read.
    await waitFor(() => expect(saw).toHaveTextContent("RuleApp down · service.health != healthy"));
    expect(saw).toHaveTextContent(/AcknowledgedLeo Park · /);
    expect(saw).toHaveTextContent(/SendingSent /);
    // What it's about, each a way to its own page.
    const lead = container.querySelector(".page-lead") as HTMLElement;
    expect(within(lead).getByRole("link", { name: "web" })).toHaveAttribute("href", "/apps/svc_web");
    expect(within(lead).getByRole("link", { name: "hz-1" })).toHaveAttribute("href", "/servers/srv_1");
    await expectAccessible(container);
  });

  it("shows the suspect revision, metrics and log lines from the incident read", async () => {
    const fixture = api([down()]);
    const getIncident = vi.fn(fixture.alerts?.getAlertIncident);
    const listEvents = vi.fn(() => ({ events: [] }));
    const { container } = renderAt(
      "/alerts/alt_1",
      api([down()], {
        alerts: { getAlertIncident: getIncident },
        events: { listEvents },
      }),
    );
    const evidence = await screen.findByRole("region", { name: "Incident evidence" });
    const change = within(evidence).getByRole("link", { name: "Deploy web 1.5" });
    expect(change).toHaveAttribute("href", "/changes/chg_bad");
    expect(change.closest("li")).toHaveTextContent("r2Leo Park");
    expect(within(evidence).getByText("Possible trigger")).toBeVisible();
    expect(
      within(evidence).getByText("This was the latest change to the affected app before the alert fired."),
    ).toBeVisible();
    expect(within(evidence).getByRole("link", { name: "Restore web" })).toHaveAttribute("href", "/changes/chg_fix");
    expect(within(evidence).getByRole("heading", { name: "CPU" })).toBeVisible();
    expect(container.querySelectorAll(".dw-ts-marker")).toHaveLength(2);
    expect(within(evidence).getByText("ERROR can't reach the database")).toBeVisible();
    expect(within(evidence).getByRole("link", { name: "Full deploy log" })).toHaveAttribute(
      "href",
      "/apps/svc_web/logs?change=chg_bad",
    );
    expect(within(evidence).getByRole("link", { name: "Logs at firing time" })).toHaveAttribute(
      "href",
      expect.stringMatching(/^\/apps\/svc_web\/logs\?from=\d+&to=\d+$/),
    );
    expect(getIncident.mock.calls[0]?.[0]).toMatchObject({ id: "alt_1" });
    expect(listEvents).not.toHaveBeenCalled();
  });

  it("opens a rollback plan with the previous revision", async () => {
    const rollBackService = vi.fn<NonNullable<NonNullable<Api["services"]>["rollBackService"]>>(() => ({
      change: webPlanned(),
    }));
    const applyChange = vi.fn(() => ({}));
    renderAt(
      "/alerts/alt_1",
      api([down()], {
        services: { rollBackService },
        changes: { applyChange },
      }),
    );
    await userEvent.setup().click(await screen.findByRole("button", { name: "Roll back to r1" }));
    await screen.findByRole("dialog", { name: "Review plan" });
    expect(rollBackService.mock.calls[0]?.[0]).toMatchObject({ id: "svc_web", revision: 1n });
    expect(applyChange).not.toHaveBeenCalled();
  });

  it("tells the alert's own story beside them, and none of another alert's", async () => {
    renderAt("/alerts/alt_1", api([down()]));
    const own = await screen.findByRole("region", { name: "This alert" });
    expect(await within(own).findByText("Alert opened: web fails its health check on hz-1")).toBeVisible();
    expect(screen.getByRole("region", { name: "What the rule saw" })).toHaveTextContent(/AcknowledgedLeo Park · /);
  });

  it("says when no channel took what it sent", async () => {
    renderAt("/alerts/alt_1", api([down({ undelivered: true })]));
    const saw = await screen.findByRole("region", { name: "What the rule saw" });
    expect(saw).toHaveTextContent("SendingFailed to send");
  });

  it("lists the messages about it, by what they said and when, and how each went", async () => {
    renderAt("/alerts/alt_1", api([down()]));
    const sent = await screen.findByRole("region", { name: "Messages about it" });
    await within(sent).findByText("ops-email");
    const rows = within(sent).getAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("ops-emailDelivered");
    expect(rows[1]).toHaveTextContent("ops-hookFailed");
    expect(rows[1]).toHaveTextContent("Dockwell couldn't reach the receiver.");
    expect(sent).toHaveTextContent("2 messages");
  });

  it("links a refused mail sign-in to its connection", async () => {
    const rejected = create(AlertDeliverySchema, {
      channel: "ops-email",
      outcome: { code: DeliveryCode.SIGN_IN_REFUSED, connection: "alerts-mail", status: 535 },
    });
    renderAt("/alerts/alt_1", api([down()], { alerts: { listAlertDeliveries: () => ({ deliveries: [rejected] }) } }));
    const sent = await screen.findByRole("region", { name: "Messages about it" });
    const action = await within(sent).findByRole("link", { name: "Open mail connection" });
    expect(action).toHaveAttribute("href", "/connections/alerts-mail");
    expect(sent).toHaveTextContent("The mail server refused sign-in for alerts-mail (535).");
  });

  it("draws skipped, queued, retrying, rate-limited and partial messages with their state glyphs", async () => {
    const deliveries = [
      ["pager", "Skipped", "idle", { code: DeliveryCode.RESOLVED_BEFORE_SEND }],
      ["removed", "Skipped", "idle", { code: DeliveryCode.CHANNEL_REMOVED }],
      ["queue", "Pending", "cobalt", { code: DeliveryCode.PENDING }],
      ["retry", "Retrying", "cobalt", { code: DeliveryCode.PENDING, lastAttempt: { code: DeliveryCode.UNREACHABLE } }],
      [
        "ntfy",
        "Rate limited",
        "warning",
        { code: DeliveryCode.PENDING, lastAttempt: { code: DeliveryCode.RATE_LIMITED } },
      ],
      ["mail", "Partially delivered", "warning", { code: DeliveryCode.SOME_RECIPIENTS_REFUSED }],
    ] as const;
    renderAt(
      "/alerts/alt_1",
      api([down()], {
        alerts: {
          listAlertDeliveries: () => ({
            deliveries: deliveries.map(([channel, , , outcome]) => ({ channel, outcome, ok: channel === "mail" })),
          }),
        },
      }),
    );
    const sent = await screen.findByRole("region", { name: "Messages about it" });
    for (const [channel, label, tone] of deliveries) {
      const badge = (await within(sent).findByText(channel)).closest(".dw-status");
      expect(badge).toHaveClass(`dw-tone-${tone}`);
      expect(badge).toHaveTextContent(label);
    }
  });

  it("loads messages in place, then offers a retry and only shows the empty state after success", async () => {
    let fail: () => void = () => {};
    const listAlertDeliveries = vi
      .fn()
      .mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            fail = () => reject(new ConnectError("Deliveries are unavailable", Code.Unavailable));
          }),
      )
      .mockResolvedValue({ deliveries: [] });
    renderAt("/alerts/alt_1", api([down()], { alerts: { listAlertDeliveries } }));
    const sent = await screen.findByRole("region", { name: "Messages about it" });
    expect(await within(sent).findByText("Loading alert deliveries")).toBeInTheDocument();
    expect(sent.querySelector("[aria-busy=true] .dw-skeleton")).toBeInTheDocument();
    expect(within(sent).queryByText("Nothing was sent for it.")).toBeNull();
    fail();
    expect(await within(sent).findByText("Can't load alert deliveries")).toBeVisible();
    expect(within(sent).queryByText("Nothing was sent for it.")).toBeNull();
    await userEvent.setup().click(within(sent).getByRole("button", { name: "Try again" }));
    expect(await within(sent).findByText("Nothing was sent for it.")).toBeVisible();
    expect(listAlertDeliveries).toHaveBeenCalledTimes(2);
  });

  it("says how it ended once it resolved, and how long it lasted", async () => {
    renderAt(
      "/alerts/alt_1",
      api([
        down({
          state: AlertState.RESOLVED,
          resolveTime: ago(2),
          acknowledgeTime: undefined,
          acknowledgedBy: undefined,
        }),
      ]),
    );
    const saw = await screen.findByRole("region", { name: "What the rule saw" });
    expect(saw).toHaveTextContent("Lasted18 min");
    expect(saw).toHaveTextContent("AcknowledgedNobody did");
    expect(screen.getByText(/^It resolved .*, after 18 min\.$/)).toBeVisible();
    expect(await screen.findByRole("region", { name: "Incident evidence" })).toHaveTextContent("Deploy web 1.5");
  });

  it("shows quiet changes and unavailable logs", async () => {
    renderAt(
      "/alerts/alt_1",
      api([down()], {
        alerts: {
          getAlertIncident: () => ({
            alert: down(),
            serviceId: "svc_web",
            changesApplicable: true,
            logState: IncidentLogState.NOT_KEPT,
          }),
        },
      }),
    );
    expect(await screen.findByText("Nothing changed in the 30 minutes before")).toBeVisible();
    expect(screen.getByText("No app logs were kept for this window")).toBeVisible();
    expect(screen.getByRole("link", { name: "Logs at firing time" })).toBeVisible();
  });

  it("shows the missing state when the alert has expired", async () => {
    renderAt("/alerts/alt_gone", api([down()]));
    expect(await screen.findByRole("heading", { level: 2, name: "This alert is no longer available" })).toBeVisible();
    expect(screen.getByRole("link", { name: "Open Activity" })).toHaveAttribute("href", "/activity?kind=alerts");
    expect(screen.queryByRole("region", { name: "What the rule saw" })).toBeNull();
  });

  it("links to Activity for an uptime check without a managed app", async () => {
    const alert = down({ condition: Condition.CHECK_DOWN, serverId: "", subjectId: "chk_external" });
    renderAt("/alerts/alt_1", api([alert], { alerts: { getAlertIncident: () => ({ alert }) } }));
    expect(await screen.findByRole("link", { name: "Open Activity" })).toHaveAttribute(
      "href",
      "/activity?kind=changes",
    );
    expect(screen.queryByText("Nothing changed in the 30 minutes before")).toBeNull();
  });

  it.each([
    // The fleet doesn't list it here, so it reads by the name the incident has.
    [IncidentLogState.SERVER_AWAY, "hz-1 is away, so its logs can't be read now"],
    [IncidentLogState.TIMED_OUT, "Reading app logs timed out"],
  ] as const)("offers an action for unavailable logs (%s)", async (logState, message) => {
    const getAlertIncident = vi.fn(() => ({ alert: down(), serviceId: "svc_web", changesApplicable: true, logState }));
    renderAt("/alerts/alt_1", api([down()], { alerts: { getAlertIncident } }));
    expect(await screen.findByText(message)).toBeVisible();
    if (logState === IncidentLogState.SERVER_AWAY) {
      expect(screen.getByRole("link", { name: "Check server" })).toHaveAttribute("href", "/servers/srv_1");
    } else {
      await userEvent.setup().click(screen.getByRole("button", { name: "Retry" }));
      await waitFor(() => expect(getAlertIncident).toHaveBeenCalledTimes(2));
    }
    expect(screen.getByRole("link", { name: "Logs at firing time" })).toBeVisible();
  });

  // An older agent serves the lines before firing alone (#979).
  it("says what an older agent can't read, and offers to upgrade it", async () => {
    renderAt(
      "/alerts/alt_1",
      api([down()], {
        alerts: {
          getAlertIncident: () => ({
            alert: down(),
            serviceId: "svc_web",
            serverId: "srv_1",
            serverName: "hz-1",
            changesApplicable: true,
            logs: [{ container: "web-1", line: { time: ago(21), text: "ERROR can't reach the database" } }],
            logState: IncidentLogState.AVAILABLE,
            logsAfterNeedAgentUpdate: true,
          }),
        },
      }),
    );
    expect(await screen.findByText("Upgrade the agent on hz-1 to see the lines after it fired")).toBeVisible();
    expect(screen.getByText("ERROR can't reach the database")).toBeVisible();
    expect(screen.getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_1&action=upgrade",
    );
  });

  it("never says logs aren't available when an older agent had nothing before firing", async () => {
    renderAt(
      "/alerts/alt_1",
      api([down()], {
        alerts: {
          getAlertIncident: () => ({
            alert: down(),
            serviceId: "svc_web",
            serverId: "srv_1",
            serverName: "hz-1",
            changesApplicable: true,
            logState: IncidentLogState.NOT_KEPT,
            logsAfterNeedAgentUpdate: true,
          }),
        },
      }),
    );
    expect(await screen.findByText("No lines were kept from the 5 minutes before it fired")).toBeVisible();
    expect(screen.getByText("Upgrade the agent on hz-1 to see the lines after it fired")).toBeVisible();
    expect(screen.queryByText("App logs aren't available for this window")).toBeNull();
    expect(screen.queryByText("No app logs were kept for this window")).toBeNull();
    expect(screen.getByRole("link", { name: "Upgrade agent" })).toBeVisible();
  });

  // A crash loop or a long-open alert keeps the rows nearest firing, and says so (#979).
  it("says when a list is cut, with the full history in Activity", async () => {
    const resolved = down({ state: AlertState.RESOLVED, resolveTime: ago(2) });
    const health = Array.from({ length: 30 }, (_, i) =>
      create(EventSchema, {
        id: `evt_h${i}`,
        action: "service.health",
        kind: EventKind.HEALTH,
        time: ago(20 - i / 10),
        health: { serverName: "hz-1", state: i % 2 ? HealthState.HEALTHY : HealthState.UNHEALTHY },
      }),
    );
    renderAt(
      "/alerts/alt_1",
      api([resolved], {
        alerts: {
          getAlertIncident: () => ({
            alert: resolved,
            serviceId: "svc_web",
            windowStart: ago(50),
            windowEnd: ago(10),
            changesApplicable: true,
            changes: [suspect],
            changesCut: true,
            changesWhileOpen: [{ changeId: "chg_fix", summary: "Restore web", time: ago(10) }],
            changesWhileOpenCut: true,
            events: health,
            eventsCut: true,
            logState: IncidentLogState.AVAILABLE,
          }),
        },
      }),
    );
    await screen.findByText("Restore web");
    const notes = screen.getAllByRole("link", { name: "See all in Activity" });
    expect(notes).toHaveLength(3);
    expect(screen.getByText("Showing the 1 nearest firing")).toBeVisible();
    // Since firing, the first rows were kept: the note says so, above the list, where the rest were cut.
    const since = screen.getByText("Showing the first 1 since it fired");
    expect(
      since.compareDocumentPosition(screen.getByText("Restore web")) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(screen.getByText("Showing the first 30 since it fired")).toBeVisible();
    const fired = NOW - 20 * 60_000;
    const hrefs = notes.map((a) => new URL(a.getAttribute("href") ?? "", "http://x").searchParams);
    expect(Object.fromEntries(hrefs[0] as URLSearchParams)).toEqual({
      resource: "svc_web",
      kind: "changes",
      from: String(NOW - 50 * 60_000),
      to: String(fired),
    });
    expect(Object.fromEntries(hrefs[1] as URLSearchParams)).toEqual({
      resource: "svc_web",
      kind: "changes",
      from: String(fired),
      to: String(NOW - 2 * 60_000),
    });
    // Health is narrowed to the app on its server, as the list was read.
    expect(Object.fromEntries(hrefs[2] as URLSearchParams)).toEqual({
      resource: "svc_web",
      server: "srv_1",
      kind: "health",
      from: String(fired),
      to: String(fired + 10 * 60_000),
    });
  });

  // A check that leads to several apps has no app or server to narrow Activity to (#979's review, L2).
  it("says why a cut list without an app or a server links nowhere", async () => {
    const check = down({ condition: Condition.CHECK_DOWN, serverId: "", subjectId: "chk_web" });
    renderAt(
      "/alerts/alt_1",
      api([check], {
        alerts: {
          getAlertIncident: () => ({
            alert: check,
            windowStart: ago(50),
            changesApplicable: true,
            changes: [suspect],
            changesCut: true,
          }),
        },
      }),
    );
    expect(await screen.findByText("Showing the 1 nearest firing")).toBeVisible();
    expect(screen.getByText("The rest are spread over the apps this check leads to")).toBeVisible();
    expect(screen.queryByRole("link", { name: "See all in Activity" })).toBeNull();
  });

  // A route that can't be read stays so until it's removed: the page offers that, not a retry (#979's review, L3).
  it("offers to remove a route that can't be read, in place of a retry that can't help", async () => {
    const check = down({ condition: Condition.CHECK_DOWN, serverId: "", subjectId: "chk_web" });
    const proposed: unknown[] = [];
    renderAt(
      "/alerts/alt_1",
      api([check], {
        changes: {
          proposeChange: (req) => {
            proposed.push(req.edits);
            return { change: webPlanned() };
          },
        },
        alerts: {
          getAlertIncident: () => ({
            alert: check,
            checkAppUnavailable: true,
            unreadableRoute: "shop",
            unreadableRouteEnvironmentId: "env_prod",
          }),
        },
      }),
    );
    const failed = await screen.findByRole("alert");
    expect(failed).toHaveTextContent("Route shop can't be read, so this check couldn't be matched to its app");
    expect(within(failed).queryByRole("button", { name: "Retry" })).toBeNull();
    await userEvent.setup().click(within(failed).getByRole("button", { name: "Remove route" }));
    await waitFor(() =>
      expect(proposed).toEqual([
        [
          expect.objectContaining({
            resource: expect.objectContaining({ kind: "route", scope: "env_prod", name: "shop" }),
            delete: true,
          }),
        ],
      ]),
    );
  });

  it("checks an away server that a failed change named, with the command that starts its agent", async () => {
    const failed = down({ condition: Condition.CHANGE_FAILED, serverId: "", serverName: "", subjectId: "chg_bad" });
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_2", name: "hz-2", connection: Connection.UNREACHABLE, lastSeenTime: ago(4) })),
      snapshotComplete,
    );
    renderAt(
      "/alerts/alt_1",
      api([failed], {
        servers: { watchServers: watch.stream },
        alerts: {
          getAlertIncident: () => ({
            alert: failed,
            serviceId: "svc_web",
            serverId: "srv_2",
            serverName: "hz-2",
            changesApplicable: true,
            logState: IncidentLogState.SERVER_AWAY,
          }),
        },
      }),
    );
    expect(
      await screen.findByText(/^hz-2 is down, so its logs can't be read now · Last heard 4 min ago$/),
    ).toBeVisible();
    expect(screen.getByRole("link", { name: "Check server" })).toHaveAttribute("href", "/servers/srv_2");
    expect(screen.getByRole("button", { name: "Copy the restart command" })).toBeVisible();
  });

  // A route that can't be read costs the check's app match alone: Acknowledge stays (#979).
  it("keeps the page when a check can't be matched to its app, with a retry for that alone", async () => {
    const check = down({
      condition: Condition.CHECK_DOWN,
      serverId: "",
      subjectId: "chk_web",
      acknowledgeTime: undefined,
      acknowledgedBy: undefined,
    });
    const getAlertIncident = vi.fn(() => ({ alert: check, checkAppUnavailable: true }));
    const acknowledgeAlert = vi.fn(() => ({}));
    renderAt("/alerts/alt_1", api([check], { alerts: { getAlertIncident, acknowledgeAlert } }));
    const failed = await screen.findByRole("alert");
    expect(failed).toHaveTextContent("This check couldn't be matched to its app, so its changes and logs aren't shown");
    expect(screen.queryByRole("link", { name: "Open Activity" })).toBeNull();
    const user = userEvent.setup();
    await user.click(within(failed).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(getAlertIncident).toHaveBeenCalledTimes(2));
    await user.click(screen.getByRole("button", { name: "Acknowledge" }));
    await waitFor(() => expect(acknowledgeAlert).toHaveBeenCalledTimes(1));
  });

  it("preserves acknowledgement when metrics fail", async () => {
    const alert = down({ acknowledgeTime: undefined, acknowledgedBy: undefined });
    const acknowledgeAlert = vi.fn(() => ({}));
    renderAt(
      "/alerts/alt_1",
      api([alert], {
        alerts: { getAlertIncident: () => ({ alert, metricsUnavailable: true }), acknowledgeAlert },
      }),
    );
    expect(await screen.findByText("Some metrics couldn't be loaded")).toBeVisible();
    expect(screen.queryByText("No metrics were recorded in this window")).toBeNull();
    await userEvent.setup().click(screen.getByRole("button", { name: "Acknowledge" }));
    await waitFor(() => expect(acknowledgeAlert).toHaveBeenCalledTimes(1));
  });

  it("goes back with the header's arrow on a phone", async () => {
    onPhone();
    renderAt("/alerts/alt_1", api([down()]));
    await screen.findByRole("heading", { level: 1, name: "web fails its health check on hz-1" });
    const back = screen.getByRole("link", { name: "Back to alerts" });
    expect(back).toHaveClass("mobile-header-button");
    expect(back).toHaveAttribute("href", "/alerts");
  });

  it("shows server evidence for a disk alert", async () => {
    const disk = down({ condition: Condition.DISK_FULL, subjectId: "", subjectName: "", where: "/var", value: 93 });
    renderAt(
      "/alerts/alt_1",
      api([disk], {
        alerts: {
          getAlertIncident: () => ({
            alert: disk,
            windowStart: ago(50),
            windowEnd: ago(10),
            metrics: [{ kind: IncidentMetricKind.DISK_PERCENT, points: [{ time: ago(20), value: 94 }] }],
            logState: IncidentLogState.NOT_APPLICABLE,
          }),
        },
      }),
    );
    const saw = await screen.findByRole("region", { name: "What the rule saw" });
    expect(saw).toHaveTextContent("Mount point/var");
    expect(saw).toHaveTextContent("93%");
    expect(await screen.findByRole("heading", { name: "Fullest disk" })).toBeVisible();
    expect(screen.queryByRole("button", { name: /^Roll back/ })).toBeNull();
    expect(screen.queryByRole("heading", { name: "App logs near firing" })).toBeNull();
  });
});
