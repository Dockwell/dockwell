// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ActorKind,
  type AlertChannelInfo,
  AlertChannelInfoSchema,
  AlertDeliveryOutcomeSchema,
  AlertDeliverySchema,
  AlertRuleInfoSchema,
  AlertState,
  ChangeSchema,
  ChangeState,
  AlertRule_Condition as Condition,
  ConnectionInfoSchema,
  ConnectionReach,
  AlertDeliveryOutcome_Code as DeliveryCode,
  AlertDeliveryOutcome_Reason as DeliveryReason,
  LinkKind,
  LinkPart,
  type ProposeChangeRequest,
  Role,
  AlertEmail_Security as Security,
  AlertRule_Severity as Severity,
  SmtpSecurity,
  type TestAlertChannelRequest,
  TokenScope,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { formatClock, formatDateTime, formatDay } from "../../lib/format";
import { expectAccessible } from "../../test/a11y";
import { authState, mira } from "../../test/auth";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, sample, snapshotComplete } from "../../test/servers";

const NOW = new Date();
const THREE_DAYS_AGO = new Date(NOW.getTime() - 3 * 24 * 3_600_000);

function aChannel(init: MessageInitShape<typeof AlertChannelInfoSchema>): AlertChannelInfo {
  return create(AlertChannelInfoSchema, init);
}

const ops = aChannel({
  id: "ach_ops",
  name: "ops-email",
  type: "email",
  target: "ops@example.com",
  rules: 9,
  channel: {
    to: {
      case: "email",
      value: {
        host: "smtp.example.com",
        port: 587,
        security: Security.STARTTLS,
        username: "alerts",
        from: "alerts@example.com",
        to: ["ops@example.com"],
      },
    },
  },
  sealed: ["email.password"],
  last: {
    time: timestampFromDate(NOW),
    ok: true,
    said: "accepted by smtp.example.com",
    about: "web is down on hz-1",
    channel: "ops-email",
  },
});

const phones = aChannel({
  id: "ach_push",
  name: "phones",
  type: "ntfy",
  target: "ntfy.sh",
  rules: 2,
  channel: { to: { case: "ntfy", value: { server: "https://ntfy.sh" } } },
  sealed: ["ntfy.topic"],
  last: {
    time: timestampFromDate(NOW),
    ok: false,
    said: "403 Forbidden: forbidden",
    about: "Test message",
    channel: "phones",
  },
});

const rules = [
  create(AlertRuleInfoSchema, {
    id: "alr_down",
    name: "app-down",
    title: "App down",
    expression: "app.health == down",
    spec: { condition: Condition.SERVICE_DOWN, severity: Severity.CRITICAL },
  }),
  create(AlertRuleInfoSchema, {
    id: "alr_disk",
    name: "disk-full",
    title: "Disk above 90%",
    expression: "disk.percent > 90",
    spec: { condition: Condition.DISK_FULL, threshold: 90, severity: Severity.WARNING, channels: ["ops-email"] },
  }),
];

function api(channels: AlertChannelInfo[], more: Api = {}): Api {
  return {
    ...more,
    alerts: {
      listAlertChannels: () => ({ channels }),
      listAlertRules: () => ({ rules }),
      listAlerts: () => ({}),
      listAlertDeliveries: () => ({
        deliveries: [
          { time: timestampFromDate(NOW), ok: true, about: "web is down on hz-1", channel: "ops-email" },
          { time: timestampFromDate(NOW), ok: false, about: "web is down on hz-1", channel: "phones", said: "403" },
        ],
      }),
      ...more.alerts,
    },
  };
}

/** A row of the channels' table, as the deliveries below name channels too. */
async function channelRow(name: RegExp) {
  return within(await screen.findByRole("table", { name: "Alert channels" })).getByRole("row", { name });
}

function planned() {
  return vi.fn((req: ProposeChangeRequest) => {
    void req;
    return { change: create(ChangeSchema, { id: "chg_1", state: ChangeState.PLANNED, plan: { fingerprint: "abc" } }) };
  });
}

describe("Alert channels", () => {
  it("lists each channel, how its last message went and what uses it, and routes each severity", async () => {
    const { container } = renderAt("/alerts/channels", api([ops, phones]));
    const table = await screen.findByRole("table", { name: "Alert channels" });
    const email = within(table).getByRole("row", { name: /ops-email/ });
    expect(email).toHaveTextContent("ops@example.com");
    expect(email).toHaveTextContent("Delivered");
    expect(email).toHaveTextContent("9 rules");
    expect(within(table).getByRole("row", { name: /phones/ })).toHaveTextContent("Failing");
    expect(screen.getByText(/2 channels · 1 failing/)).toBeVisible();
    // One message to two channels is one row, which says where it failed.
    const sent = screen.getByRole("table", { name: "Messages sent lately" });
    expect(within(sent).getAllByRole("row")).toHaveLength(2);
    const delivery = within(sent).getByRole("row", { name: /web is down on hz-1/ });
    expect(within(delivery).getByText("Failed").closest(".alerts-delivery-result")).toHaveTextContent("phones");
    // A rule that names no channel reaches every one; disk-full names one.
    const routing = screen.getByRole("region", { name: "Routing" });
    expect(routing).toHaveTextContent(/Critical1 ruleops-emailphones/);
    expect(routing).toHaveTextContent(/Warning1 ruleops-email$|Warning1 ruleops-email[^p]/);
    expect(screen.getByRole("link", { name: /Channels/ })).toHaveAttribute("aria-current", "page");
    await expectAccessible(container);
  });

  it("shows the subject of a successful last delivery", async () => {
    renderAt("/alerts/channels", api([ops]));
    const table = await screen.findByRole("table", { name: "Alert channels" });
    expect(within(table).getByText("web is down on hz-1")).toBeVisible();
    expect(within(table).queryByText(/The receiver accepted the message/)).toBeNull();
  });

  it.each(["en", "zh-CN"] as const)("counts only failed channels and messages in %s", async (locale) => {
    if (locale === "zh-CN") onPhone();
    await activateLocale(locale);
    const outcomes = [
      ["pager", { code: DeliveryCode.RESOLVED_BEFORE_SEND }],
      ["removed", { code: DeliveryCode.CHANNEL_REMOVED }],
      ["queue", { code: DeliveryCode.PENDING }],
      ["retry", { code: DeliveryCode.PENDING, lastAttempt: { code: DeliveryCode.UNREACHABLE } }],
      ["ntfy-oncall", { code: DeliveryCode.PENDING, reason: DeliveryReason.WAIT_RATE_LIMIT }],
      ["mail", { code: DeliveryCode.SOME_RECIPIENTS_REFUSED }],
      ["hook", { code: DeliveryCode.RECEIVER_REFUSED }],
    ] as const;
    const deliveries = outcomes.map(([channel, outcome]) => ({
      channel,
      outcome,
      time: timestampFromDate(NOW),
      about: "hz-1",
      ok: channel === "mail",
    }));
    const channels = deliveries.map((last) =>
      aChannel({ id: last.channel, name: last.channel, type: "webhook", last }),
    );
    renderAt("/alerts/channels", api(channels, { alerts: { listAlertDeliveries: () => ({ deliveries }) } }));

    const zh = locale === "zh-CN";
    expect(await screen.findByText(zh ? /7 个渠道 · 1 个发送失败/ : /1 channel failing/)).toBeVisible();
    expect(screen.queryByText("Alerts aren't reaching anyone")).toBeNull();
    const recent = screen.getByText(zh ? "最近的发送" : "Recent deliveries").parentElement;
    expect(recent).toHaveTextContent(zh ? /1 个失败/ : "1 failed");
    const failure = screen.getByText(zh ? "失败" : "Failed").closest(".alerts-delivery-result");
    expect(failure).toHaveTextContent("hook");
    for (const label of zh
      ? ["已跳过", "待发送", "正在重试", "已限流", "部分送达"]
      : ["Skipped", "Pending", "Retrying", "Rate limited", "Partially delivered"]) {
      const badges = screen.getAllByText(label);
      expect(badges.some((badge) => badge.closest(".alerts-delivery-result"))).toBe(true);
      expect(badges.some((badge) => !badge.closest(".alerts-delivery-result"))).toBe(true);
    }
  });

  it.each(["desktop", "phone"])("localizes Dockwell's recent delivery subjects on %s", async (layout) => {
    if (layout === "phone") onPhone();
    await activateLocale("zh-CN");
    renderAt(
      "/alerts/channels",
      api([ops], {
        alerts: {
          listAlertDeliveries: () => ({
            deliveries: [
              { about: "Test message", channel: "ops-email", ok: true },
              { about: "Resolved: hz-1", channel: "ops-email", ok: true },
            ],
          }),
        },
      }),
    );
    expect(await screen.findByText("测试消息")).toBeVisible();
    expect(screen.getByText("已恢复：hz-1")).toBeVisible();
  });

  it("gives the recent deliveries their own loading and retry states", async () => {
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
    renderAt("/alerts/channels", api([ops], { alerts: { listAlertDeliveries } }));
    const loading = await screen.findByText("Loading alert deliveries");
    expect(loading.nextElementSibling?.querySelector(".dw-skeleton")).toBeInTheDocument();
    expect(screen.queryByText("Nothing sent yet")).toBeNull();
    fail();
    expect(await screen.findByText("Can't load alert deliveries")).toBeVisible();
    await userEvent.setup().click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Nothing sent yet")).toBeVisible();
  });

  it("sends a test by name from the list, and says what the far end answered", async () => {
    const user = userEvent.setup();
    const asked: TestAlertChannelRequest[] = [];
    renderAt(
      "/alerts/channels",
      api([ops, phones], {
        alerts: {
          testAlertChannel: (req) => {
            asked.push(req);
            return { delivery: { ok: false, said: "403 Forbidden: forbidden" } };
          },
        },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Send a test to phones" }));
    const result = (await screen.findByText("The test didn't reach phones")).closest(".dw-callout");
    expect(result?.querySelector('q[translate="no"]')).toHaveTextContent("Forbidden: forbidden");
    expect(asked).toHaveLength(1);
    expect(asked[0]?.name).toBe("phones");
    expect(asked[0]?.channel).toBeUndefined();
  });

  it("says where alerts can go when there's nowhere yet", async () => {
    const user = userEvent.setup();
    renderAt("/alerts/channels", api([]));
    expect(await screen.findByText("Nowhere to send alerts yet")).toBeVisible();
    expect(screen.getByText(/no channel yet/)).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Add channel" }));
    expect(await screen.findByRole("dialog", { name: "Add a channel" })).toBeVisible();
  });

  it("reads the same rule count across the Alerts head, Rules tab badge, empty state and Channels tab (E1)", async () => {
    const mixed = [
      ...Array.from({ length: 15 }, (_, i) =>
        create(AlertRuleInfoSchema, {
          id: `alr_on_${i}`,
          name: `rule-${i}`,
          title: `Rule ${i}`,
          expression: "cpu > 90",
          spec: { condition: Condition.DISK_FULL, severity: Severity.WARNING, disabled: false },
        }),
      ),
      create(AlertRuleInfoSchema, {
        id: "alr_off",
        name: "rule-off",
        title: "Off rule",
        expression: "disk > 95",
        spec: { condition: Condition.DISK_FULL, severity: Severity.WARNING, disabled: true },
      }),
    ];
    const alertsView = renderAt(
      "/alerts",
      api([], {
        alerts: {
          listAlerts: () => ({ alerts: [], firing: 0 }),
          listAlertRules: () => ({ rules: mixed }),
        },
      }),
    );
    expect(await screen.findByText("Nothing open · 15 of 16 rules on · no channel yet")).toBeVisible();
    expect(screen.getByRole("link", { name: /Rules\s*16/ })).toBeVisible();
    expect(screen.getByText("Nothing has fired")).toBeVisible();
    expect(screen.getByRole("link", { name: "Add a channel" })).toBeVisible();
    // Empty state carries no competing count.
    expect(screen.queryByText(/rules watching/)).toBeNull();
    alertsView.unmount();

    renderAt(
      "/alerts/channels",
      api([], {
        alerts: {
          listAlerts: () => ({ alerts: [], firing: 0 }),
          listAlertRules: () => ({ rules: mixed }),
        },
      }),
    );
    expect(await screen.findByText("Nothing open · 15 of 16 rules on · no channel yet")).toBeVisible();
    expect(screen.getByText("15 rules send to it once there's one.")).toBeVisible();
  });

  it("leaves Add channel off, with why, for someone who can't plan the install's channels", async () => {
    renderAt(
      "/alerts/channels",
      api([], {
        auth: {
          getAuthState: () =>
            authState({
              user: { ...mira, role: Role.UNSPECIFIED },
              grants: [{ projectId: "prj_1", role: Role.DEVELOPER }],
            }),
        },
      }),
    );
    const add = await screen.findByRole("button", { name: "Add channel" });
    expect(add).toHaveAttribute("aria-disabled", "true");
    expect(add).not.toHaveAccessibleDescription("");
  });

  it("adds email through a mail service, which fills in its server, named from its type", async () => {
    const user = userEvent.setup();
    const asked: TestAlertChannelRequest[] = [];
    const proposed = planned();
    renderAt(
      "/alerts/channels",
      api([ops], {
        alerts: {
          testAlertChannel: (req) => {
            asked.push(req);
            return { delivery: { ok: true, said: "accepted by smtp.gmail.com" } };
          },
        },
        changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Add channel" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a channel" });
    // Each service a card with its own mark, Gmail picked first.
    const services = within(sheet).getByRole("group", { name: "Mail service" });
    expect(within(services).getByRole("radio", { name: "Gmail" })).toBeChecked();
    expect(
      within(services).getByText("Gmail").closest("label")?.querySelector(".dw-brand-mark svg path"),
    ).not.toBeNull();
    // The server's settings and the name wait under Advanced, said in a line.
    expect(within(sheet).queryByLabelText("SMTP server")).toBeNull();
    expect(within(sheet).getByRole("button", { name: "Advanced" })).toHaveTextContent(
      "Named email · smtp.gmail.com:587 · STARTTLS",
    );
    const send = within(sheet).getByRole("button", { name: "Send a test" });
    await user.type(within(sheet).getByLabelText("To"), "ops@example.com, oncall@example.com");
    await user.type(within(sheet).getByLabelText("From"), "alerts@example.com");
    await user.type(within(sheet).getByLabelText(/^User/), "alerts@example.com");
    expect(send).toBeDisabled();
    await user.type(within(sheet).getByLabelText(/^Password/), "s3cret");
    await user.click(send);
    expect(await within(sheet).findByText("The test arrived")).toBeVisible();
    expect(asked[0]?.channel?.to).toMatchObject({
      case: "email",
      value: {
        host: "smtp.gmail.com",
        port: 587,
        security: Security.STARTTLS,
        to: ["ops@example.com", "oncall@example.com"],
      },
    });
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]?.resource).toMatchObject({ kind: "alert.channel", name: "email" });
  });

  it("takes another SMTP server as typed, and a name of one's own under Advanced", async () => {
    const user = userEvent.setup();
    const asked: TestAlertChannelRequest[] = [];
    const proposed = planned();
    renderAt(
      "/alerts/channels",
      api([ops], {
        alerts: {
          testAlertChannel: (req) => {
            asked.push(req);
            return { delivery: { ok: true, said: "accepted by smtp.example.net" } };
          },
        },
        changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Add channel" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a channel" });
    await user.click(within(sheet).getByRole("radio", { name: "Another SMTP server" }));
    const server = within(sheet).getByLabelText("SMTP server");
    // Another server starts empty, not as the service picked before.
    expect(server).toHaveValue("");
    await user.type(server, "smtp.example.net");
    await user.type(within(sheet).getByLabelText("To"), "ops@example.com");
    await user.type(within(sheet).getByLabelText("From"), "alerts@example.com");
    await user.type(within(sheet).getByLabelText(/^User/), "alerts");
    await user.type(within(sheet).getByLabelText(/^Password/), "s3cret");
    await user.click(within(sheet).getByRole("button", { name: "Advanced" }));
    const name = within(sheet).getByLabelText("Name");
    await user.clear(name);
    await user.type(name, "team-email");
    await user.click(within(sheet).getByRole("button", { name: "Send a test" }));
    expect(await within(sheet).findByText("The test arrived")).toBeVisible();
    expect(asked[0]?.channel?.to).toMatchObject({
      case: "email",
      value: { host: "smtp.example.net", username: "alerts" },
    });
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]?.resource).toMatchObject({ kind: "alert.channel", name: "team-email" });
  });

  it("changes a channel without asking again for what it keeps sealed", async () => {
    const user = userEvent.setup();
    const asked: TestAlertChannelRequest[] = [];
    const proposed = planned();
    renderAt(
      "/alerts/channels",
      api([ops], {
        alerts: {
          testAlertChannel: (req) => {
            asked.push(req);
            return { delivery: { ok: true, said: "accepted by smtp.example.com" } };
          },
        },
        changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    await user.click(await channelRow(/ops-email/));
    const sheet = await screen.findByRole("dialog", { name: "Change ops-email" });
    const password = within(sheet).getByLabelText(/^Password/);
    expect(password).toHaveValue("");
    expect(password).toHaveAttribute("placeholder", "Kept, sealed");
    expect(within(sheet).getByLabelText("SMTP server")).toHaveValue("smtp.example.com");
    await user.clear(within(sheet).getByLabelText("To"));
    await user.type(within(sheet).getByLabelText("To"), "team@example.com");
    await user.click(within(sheet).getByRole("button", { name: "Send a test" }));
    expect(await within(sheet).findByText("The test arrived")).toBeVisible();
    expect(asked[0]?.name).toBe("ops-email");
    expect(asked[0]?.channel?.to).toMatchObject({ case: "email", value: { password: "", to: ["team@example.com"] } });
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].summary).toBe("Change the alert channel ops-email");
  });

  it("removes a channel through a plan", async () => {
    const user = userEvent.setup();
    const proposed = planned();
    renderAt(
      "/alerts/channels",
      api([ops], { changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream } }),
    );
    await user.click(await channelRow(/ops-email/));
    await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Remove" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]).toMatchObject({
      resource: { kind: "alert.channel", name: "ops-email" },
      delete: true,
    });
  });

  it("says why a test wasn't sent, from what the control plane refused", async () => {
    const user = userEvent.setup();
    const { ConnectError, Code } = await import("@connectrpc/connect");
    renderAt(
      "/alerts/channels",
      api([ops], {
        alerts: {
          testAlertChannel: () => {
            throw new ConnectError("the to address example.invalid has no mail server", Code.InvalidArgument);
          },
        },
      }),
    );
    await user.click(await channelRow(/ops-email/));
    const sheet = await screen.findByRole("dialog", { name: "Change ops-email" });
    await user.click(within(sheet).getByRole("button", { name: "Send a test" }));
    expect(await within(sheet).findByText("Dockwell didn't send it")).toBeVisible();
    expect(within(sheet).getByText(/has no mail server/)).toBeVisible();
  });

  it("asks for the password again once the mail server it was kept for changes", async () => {
    const user = userEvent.setup();
    const asked: TestAlertChannelRequest[] = [];
    renderAt(
      "/alerts/channels",
      api([ops], {
        alerts: {
          testAlertChannel: (req) => {
            asked.push(req);
            return { delivery: { ok: true, said: "accepted by smtp.example.net" } };
          },
        },
      }),
    );
    await user.click(await channelRow(/ops-email/));
    const sheet = await screen.findByRole("dialog", { name: "Change ops-email" });
    const password = within(sheet).getByLabelText(/^Password/);
    expect(password).toHaveAttribute("placeholder", "Kept, sealed");
    const host = within(sheet).getByLabelText("SMTP server");
    await user.clear(host);
    await user.type(host, "smtp.example.net");
    // The control plane won't send the kept one there: the field says so, and nothing goes without it.
    expect(within(sheet).getByText("Its server changed, so give the password again.")).toBeVisible();
    expect(password).not.toHaveAttribute("placeholder");
    expect(within(sheet).getByRole("button", { name: "Send a test" })).toBeDisabled();
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();
    await user.type(password, "n3w-s3cret");
    await user.click(within(sheet).getByRole("button", { name: "Send a test" }));
    expect(await within(sheet).findByText("The test arrived")).toBeVisible();
    expect(asked[0]?.channel?.to).toMatchObject({
      case: "email",
      value: { host: "smtp.example.net", password: "n3w-s3cret" },
    });
    // Back on the server it was kept for, the kept one does again.
    await user.clear(password);
    await user.clear(host);
    await user.type(host, "SMTP.example.com");
    expect(within(sheet).getByText("Dockwell keeps it sealed. Leave it empty to keep it.")).toBeVisible();
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled();
  });

  it("says why a name can't be taken, with Advanced held open on it", async () => {
    const user = userEvent.setup();
    renderAt("/alerts/channels", api([ops]));
    await user.click(await screen.findByRole("button", { name: "Add channel" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a channel" });
    await user.type(within(sheet).getByLabelText("To"), "ops@example.com");
    await user.type(within(sheet).getByLabelText("From"), "alerts@example.com");
    await user.click(within(sheet).getByRole("button", { name: "Advanced" }));
    const name = within(sheet).getByLabelText("Name");
    await user.clear(name);
    expect(within(sheet).getByText("A channel needs a name: lowercase letters, digits and dashes.")).toBeVisible();
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();
    // Closing Advanced would hide why the buttons are off: it stays open.
    await user.click(within(sheet).getByRole("button", { name: "Advanced" }));
    expect(within(sheet).getByLabelText("Name")).toBeVisible();
    await user.type(name, "ops-email");
    expect(within(sheet).getByText(/Another channel has this name/)).toBeVisible();
    await user.clear(name);
    // What's typed becomes a name it can take.
    await user.type(name, "Team Hooks");
    expect(name).toHaveValue("team-hooks");
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled();
  });

  it("lists channels on a phone, with a test for each", async () => {
    onPhone();
    const user = userEvent.setup();
    const asked: TestAlertChannelRequest[] = [];
    renderAt(
      "/alerts/channels",
      api([ops], {
        alerts: {
          testAlertChannel: (req) => {
            asked.push(req);
            return { delivery: { ok: true, said: "accepted by smtp.example.com" } };
          },
        },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Send a test to ops-email" }));
    expect(await screen.findByText("The test reached ops-email")).toBeVisible();
    expect(screen.queryByRole("table", { name: "Alert channels" })).toBeNull();
    // The header's button adds one, as the page's own is for a wide screen.
    await user.click(screen.getByRole("button", { name: "Add channel" }));
    expect(await screen.findByRole("dialog", { name: "Add a channel" })).toBeVisible();
  });

  it("reads in Chinese too", async () => {
    await activateLocale("zh-CN");
    try {
      renderAt("/alerts/channels", api([ops, phones]));
      expect(await screen.findByRole("table", { name: "告警渠道" })).toBeVisible();
      expect(screen.getByText("最近的发送")).toBeVisible();
      expect(screen.getAllByText("已送达").length).toBeGreaterThan(0);
    } finally {
      await activateLocale("en");
    }
  });
});

describe("Alerts and rules", () => {
  it("adds a channel in place from an open alert that has nowhere to send", async () => {
    const user = userEvent.setup();
    renderAt(
      "/alerts",
      api([], {
        alerts: {
          listAlerts: () => ({
            alerts: [{ id: "alt_missing_channel", title: "Web is down", state: AlertState.FIRING }],
          }),
        },
      }),
    );
    expect(await screen.findByText("Nothing sent: no channel yet")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Add a channel" }));
    expect(await screen.findByRole("dialog", { name: "Add a channel" })).toBeVisible();
  });

  it("lists what fired, firing first, and each rule with where it sends", async () => {
    renderAt(
      "/alerts",
      api([ops], {
        alerts: {
          listAlerts: () => ({
            firing: 1,
            alerts: [
              {
                id: "alt_1",
                title: "web isn't running on hz-1",
                ruleName: "app-down",
                severity: Severity.CRITICAL,
                state: AlertState.FIRING,
                openTime: timestampFromDate(NOW),
                condition: Condition.SERVICE_DOWN,
                subjectId: "svc_web",
                subjectName: "web",
                serverId: "srv_1",
                serverName: "hz-1",
                variant: "unhealthy",
              },
              {
                id: "alt_2",
                title: "hz-1's disk / is 93% full",
                ruleName: "disk-full",
                condition: Condition.DISK_FULL,
                severity: Severity.WARNING,
                state: AlertState.RESOLVED,
                resolveTime: timestampFromDate(NOW),
              },
              {
                id: "alt_3",
                title: "hz-1's disk / is 91% full",
                ruleName: "disk-full",
                condition: Condition.DISK_FULL,
                severity: Severity.WARNING,
                state: AlertState.RESOLVED,
                resolveTime: timestampFromDate(THREE_DAYS_AGO),
              },
            ],
          }),
        },
      }),
    );
    // What's open is a card, as Alerts draws it. Its title is put together in the panel, from what it's about.
    const open = await screen.findByRole("region", { name: "Open" });
    const card = within(open).getByRole("article");
    expect(within(card).getByRole("heading", { level: 3 })).toHaveTextContent("web fails its health check on hz-1");
    expect(card).toHaveTextContent("Critical");
    expect(card).toHaveTextContent("App down");
    // What to do is a button, never a sentence of what to check (#794).
    expect(within(card).getByRole("link", { name: "Open the app" })).toHaveAttribute("href", "/apps/svc_web");
    // What resolved is beside it, with the way to the rest.
    const resolved = screen.getByRole("complementary", { name: "Resolved" });
    const [today, before] = within(resolved).getAllByRole("listitem");
    expect(today).toHaveTextContent("Disk full");
    // When each resolved: the time today, the day before that, the whole of it on hover.
    const todayAt = today?.querySelector(".alerts-resolved-at");
    expect(todayAt).toHaveTextContent(formatClock(NOW, "en"));
    expect(todayAt).toHaveAttribute("title", formatDateTime(NOW, "en"));
    expect(before?.querySelector(".alerts-resolved-at")).toHaveTextContent(formatDay(THREE_DAYS_AGO, "en"));
    expect(within(resolved).getByRole("link", { name: "History" })).toHaveAttribute("href", "/activity");
    expect(screen.getByText(/1 open · 2 rules · sent to 1 channel/)).toBeVisible();
  });

  it("shows each rule's own title on open and resolved alerts for the same condition, and falls back to the kind label when untitled (#952)", async () => {
    const diskRules = [
      create(AlertRuleInfoSchema, {
        id: "alr_disk_warn",
        name: "disk-warn",
        title: "Disk above 85%",
        expression: "disk.percent > 85",
        spec: { condition: Condition.DISK_FULL, threshold: 85, severity: Severity.WARNING },
      }),
      create(AlertRuleInfoSchema, {
        id: "alr_disk_crit",
        name: "disk-crit",
        title: "Disk above 95%",
        expression: "disk.percent > 95",
        spec: { condition: Condition.DISK_FULL, threshold: 95, severity: Severity.CRITICAL },
      }),
      create(AlertRuleInfoSchema, {
        id: "alr_disk_untitled",
        name: "disk-plain",
        title: "",
        expression: "disk.percent > 90",
        spec: { condition: Condition.DISK_FULL, threshold: 90, severity: Severity.WARNING },
      }),
    ];
    renderAt(
      "/alerts",
      api([ops], {
        alerts: {
          listAlertRules: () => ({ rules: diskRules }),
          listAlerts: () => ({
            firing: 3,
            alerts: [
              {
                id: "alt_open_warn",
                ruleId: "alr_disk_warn",
                ruleName: "disk-warn",
                condition: Condition.DISK_FULL,
                severity: Severity.WARNING,
                state: AlertState.FIRING,
                serverName: "hz-1",
                mount: "/data",
                value: 87,
                openTime: timestampFromDate(NOW),
              },
              {
                id: "alt_open_crit",
                ruleId: "alr_disk_crit",
                ruleName: "disk-crit",
                condition: Condition.DISK_FULL,
                severity: Severity.CRITICAL,
                state: AlertState.FIRING,
                serverName: "hz-2",
                mount: "/",
                value: 96,
                openTime: timestampFromDate(NOW),
              },
              {
                id: "alt_open_plain",
                ruleId: "alr_disk_untitled",
                ruleName: "disk-plain",
                condition: Condition.DISK_FULL,
                severity: Severity.WARNING,
                state: AlertState.FIRING,
                serverName: "hz-3",
                mount: "/var",
                value: 91,
                openTime: timestampFromDate(NOW),
              },
              {
                id: "alt_res_warn",
                ruleId: "alr_disk_warn",
                ruleName: "disk-warn",
                condition: Condition.DISK_FULL,
                severity: Severity.WARNING,
                state: AlertState.RESOLVED,
                serverName: "hz-1",
                mount: "/data",
                value: 86,
                openTime: timestampFromDate(new Date(NOW.getTime() - 600_000)),
                resolveTime: timestampFromDate(NOW),
              },
              {
                id: "alt_res_crit",
                ruleId: "alr_disk_crit",
                ruleName: "disk-crit",
                condition: Condition.DISK_FULL,
                severity: Severity.CRITICAL,
                state: AlertState.RESOLVED,
                serverName: "hz-2",
                mount: "/",
                value: 97,
                openTime: timestampFromDate(new Date(NOW.getTime() - 600_000)),
                resolveTime: timestampFromDate(NOW),
              },
              {
                id: "alt_res_plain",
                ruleId: "alr_disk_untitled",
                ruleName: "disk-plain",
                condition: Condition.DISK_FULL,
                severity: Severity.WARNING,
                state: AlertState.RESOLVED,
                serverName: "hz-3",
                mount: "/var",
                value: 92,
                openTime: timestampFromDate(new Date(NOW.getTime() - 600_000)),
                resolveTime: timestampFromDate(NOW),
              },
            ],
          }),
        },
      }),
    );

    const open = await screen.findByRole("region", { name: "Open" });
    const cards = within(open).getAllByRole("article");
    expect(cards).toHaveLength(3);
    expect(cards.find((c) => c.textContent?.includes("hz-2"))).toHaveTextContent("Disk above 95%");
    expect(cards.find((c) => c.textContent?.includes("hz-1"))).toHaveTextContent("Disk above 85%");
    expect(cards.find((c) => c.textContent?.includes("hz-3"))).toHaveTextContent("Disk full");

    const resolved = screen.getByRole("complementary", { name: "Resolved" });
    const rows = within(resolved).getAllByRole("listitem");
    expect(rows).toHaveLength(3);
    expect(rows.find((r) => r.textContent?.includes("hz-1"))).toHaveTextContent("Disk above 85%");
    expect(rows.find((r) => r.textContent?.includes("hz-2"))).toHaveTextContent("Disk above 95%");
    expect(rows.find((r) => r.textContent?.includes("hz-3"))).toHaveTextContent("Disk full");
  });

  it("draws a server's memory beside the alert that's about it, most severe first, and says what was sent", async () => {
    const hz1 = aServer({ id: "srv_1", name: "hz-1", history: [sample(20, 7.2), sample(20, 7.4), sample(20, 7.5)] });
    const watch = feed<WatchServersResponse>();
    watch.push(changed(hz1), snapshotComplete);
    const opened = timestampFromDate(new Date(NOW.getTime() - 22 * 60_000));
    renderAt(
      "/alerts",
      api([ops], {
        servers: { watchServers: watch.stream },
        alerts: {
          listAlerts: () => ({
            firing: 2,
            alerts: [
              {
                id: "alt_mem",
                ruleName: "memory-high",
                severity: Severity.WARNING,
                state: AlertState.FIRING,
                condition: Condition.MEMORY_HIGH,
                serverId: "srv_1",
                serverName: "hz-1",
                value: 94,
                openTime: opened,
                muted: true,
              },
              {
                id: "alt_down",
                ruleName: "server-unreachable",
                severity: Severity.CRITICAL,
                state: AlertState.FIRING,
                condition: Condition.SERVER_UNREACHABLE,
                serverId: "srv_2",
                serverName: "hz-2",
                openTime: opened,
                sentTime: opened,
              },
            ],
          }),
        },
      }),
    );
    const open = await screen.findByRole("region", { name: "Open" });
    expect(within(open).getByText("Most severe first")).toBeVisible();
    const [first, second] = within(open).getAllByRole("article");
    expect(first).toHaveTextContent("hz-2 can't be reached");
    expect(first).toHaveTextContent(/Sent \d\d:\d\d/);
    expect(first).toHaveTextContent(/22 min since \d\d:\d\d/);
    expect(within(first as HTMLElement).queryByRole("img")).toBeNull();
    expect(second).toHaveTextContent("hz-1 uses 94% of its memory");
    expect(second).toHaveTextContent("Held by a mute");
    // 7.5 of 8 GiB, from the minutes the control plane keeps.
    expect(await within(second as HTMLElement).findByRole("img", { name: "Memory on hz-1, now 94%" })).toBeVisible();
    expect(within(second as HTMLElement).getByRole("link", { name: "Open the server" })).toHaveAttribute(
      "href",
      "/servers/srv_1",
    );
    // A server gone quiet copies the command that starts its agent again, and opens it.
    expect(within(first as HTMLElement).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    expect(within(first as HTMLElement).getByRole("link", { name: "Open the server" })).toHaveAttribute(
      "href",
      "/servers/srv_2",
    );
    // Nothing resolved, so nothing beside them says so.
    expect(screen.queryByRole("complementary", { name: "Resolved" })).toBeNull();
  });

  describe("acknowledging", () => {
    const anAlert = (more: object = {}) => ({
      id: "alt_1",
      ruleName: "server-unreachable",
      severity: Severity.CRITICAL,
      state: AlertState.FIRING,
      condition: Condition.SERVER_UNREACHABLE,
      serverId: "srv_2",
      serverName: "hz-2",
      openTime: timestampFromDate(new Date(NOW.getTime() - 20 * 60_000)),
      ...more,
    });
    const since = timestampFromDate(new Date(NOW.getTime() - 5 * 60_000));

    it("says nobody has an alert, and takes it as yours without a plan", async () => {
      const user = userEvent.setup();
      let alert = anAlert();
      const acknowledgeAlert = vi.fn((req: { id: string }) => {
        alert = anAlert({
          acknowledgeTime: since,
          acknowledgedBy: { kind: ActorKind.USER, id: mira.id, name: mira.name },
        });
        return { alert: { id: req.id } };
      });
      const unacknowledgeAlert = vi.fn((req: { id: string }) => {
        alert = anAlert();
        return { alert: { id: req.id } };
      });
      const proposed = planned();
      renderAt(
        "/alerts",
        api([ops], {
          alerts: { listAlerts: () => ({ firing: 1, alerts: [alert] }), acknowledgeAlert, unacknowledgeAlert },
          changes: { proposeChange: proposed },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(card).toHaveTextContent("Not acknowledged");
      await user.click(within(card).getByRole("button", { name: "Acknowledge: hz-2 can't be reached" }));
      await waitFor(() => expect(card).toHaveTextContent("Acknowledged by you · 5 min ago"));
      // Said to someone who can't see it change.
      expect(within(card).getByRole("status")).toHaveTextContent("Acknowledged by you · 5 min ago");
      expect(acknowledgeAlert.mock.calls[0]?.[0]).toMatchObject({ id: "alt_1" });
      // Yours is taken back, not taken again.
      expect(within(card).queryByRole("button", { name: /^Acknowledge/ })).toBeNull();
      await user.click(
        within(card).getByRole("button", { name: "Take back your acknowledgement of: hz-2 can't be reached" }),
      );
      await waitFor(() => expect(card).toHaveTextContent("Not acknowledged"));
      expect(unacknowledgeAlert.mock.calls[0]?.[0]).toMatchObject({ id: "alt_1" });
      // An audited action, as a mute is: nothing is planned.
      expect(proposed).not.toHaveBeenCalled();
    });

    it("names who has it, and offers to take it over", async () => {
      const user = userEvent.setup();
      const acknowledgeAlert = vi.fn((req: { id: string }) => ({ alert: { id: req.id } }));
      renderAt(
        "/alerts",
        api([ops], {
          alerts: {
            listAlerts: () => ({
              firing: 1,
              alerts: [
                anAlert({
                  acknowledgeTime: since,
                  acknowledgedBy: { kind: ActorKind.USER, id: "usr_leo", name: "Leo Park" },
                }),
              ],
            }),
            acknowledgeAlert,
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(card).toHaveTextContent("Acknowledged by Leo Park · 5 min ago");
      // A person has no mark: only what isn't one does.
      expect(card.querySelector(".alerts-card-by")).toBeNull();
      expect(within(card).queryByRole("button", { name: /^Take back/ })).toBeNull();
      await user.click(within(card).getByRole("button", { name: "Take over from Leo Park: hz-2 can't be reached" }));
      await waitFor(() => expect(acknowledgeAlert).toHaveBeenCalledOnce());
    });

    it("says what the control plane refused, on the card, and reads the alerts again", async () => {
      const user = userEvent.setup();
      const { ConnectError, Code } = await import("@connectrpc/connect");
      const listAlerts = vi.fn(() => ({ firing: 1, alerts: [anAlert()] }));
      renderAt(
        "/alerts",
        api([ops], {
          alerts: {
            listAlerts,
            acknowledgeAlert: () => {
              throw new ConnectError(
                "that alert resolved, so there's nothing left to be on",
                Code.FailedPrecondition,
                new Headers({ "Dockwell-Error": "alert_resolved" }),
              );
            },
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      const before = listAlerts.mock.calls.length;
      await user.click(within(card).getByRole("button", { name: /^Acknowledge:/ }));
      expect(await within(card).findByText("That didn't take")).toBeVisible();
      expect(card).toHaveTextContent("That alert resolved, so there's nothing left to be on.");
      await waitFor(() => expect(listAlerts.mock.calls.length).toBeGreaterThan(before));
      // It stays through the re-read, to be read, until it's closed.
      expect(within(card).getByText("That didn't take")).toBeVisible();
      await user.click(within(card).getByRole("button", { name: "Close" }));
      expect(within(card).queryByText("That didn't take")).toBeNull();
    });

    it("clears a card's refusal when that card is asked again, and leaves another card's alone", async () => {
      const user = userEvent.setup();
      const { ConnectError, Code } = await import("@connectrpc/connect");
      let refuse = true;
      renderAt(
        "/alerts",
        api([ops], {
          alerts: {
            listAlerts: () => ({
              firing: 2,
              alerts: [anAlert(), anAlert({ id: "alt_2", serverId: "srv_3", serverName: "hz-3" })],
            }),
            acknowledgeAlert: (req: { id: string }) => {
              if (refuse) throw new ConnectError("someone else has that alert now", Code.FailedPrecondition);
              return { alert: { id: req.id } };
            },
          },
        }),
      );
      const [first, second] = within(await screen.findByRole("region", { name: "Open" })).getAllByRole("article");
      await user.click(within(first as HTMLElement).getByRole("button", { name: /^Acknowledge:/ }));
      await user.click(within(second as HTMLElement).getByRole("button", { name: /^Acknowledge:/ }));
      await within(first as HTMLElement).findByText("That didn't take");
      await within(second as HTMLElement).findByText("That didn't take");
      refuse = false;
      await user.click(within(second as HTMLElement).getByRole("button", { name: /^Acknowledge:/ }));
      await waitFor(() => expect(within(second as HTMLElement).queryByText("That didn't take")).toBeNull());
      expect(within(first as HTMLElement).getByText("That didn't take")).toBeVisible();
    });

    it("shows a card as busy while it's asked, and only that card", async () => {
      const user = userEvent.setup();
      let answer: () => void = () => {};
      const asked = new Promise<void>((resolve) => {
        answer = resolve;
      });
      renderAt(
        "/alerts",
        api([ops], {
          alerts: {
            listAlerts: () => ({
              firing: 2,
              alerts: [anAlert(), anAlert({ id: "alt_2", serverId: "srv_3", serverName: "hz-3" })],
            }),
            acknowledgeAlert: async (req: { id: string }) => {
              await asked;
              return { alert: { id: req.id } };
            },
          },
        }),
      );
      const [first, second] = within(await screen.findByRole("region", { name: "Open" })).getAllByRole("article");
      const button = (card: HTMLElement | undefined) =>
        within(card as HTMLElement).getByRole("button", { name: /^Acknowledge:/ });
      await user.click(button(first));
      await waitFor(() => expect(button(first)).toHaveAttribute("aria-busy", "true"));
      expect(button(second)).not.toHaveAttribute("aria-busy", "true");
      answer();
      await waitFor(() => expect(button(first)).not.toHaveAttribute("aria-busy", "true"));
    });

    it("names a token as a token, as Activity does, and never as you", async () => {
      const held = (acknowledgedBy: object) => anAlert({ acknowledgeTime: since, acknowledgedBy });
      renderAt(
        "/alerts",
        api([ops], {
          alerts: {
            listAlerts: () => ({
              firing: 3,
              alerts: [
                // A token called what a person is called: its mark says what it is.
                held({ kind: ActorKind.TOKEN, id: "tok_1", name: "Leo Park" }),
                // The CLI's own token on the control server, by where it was made, not by its name.
                {
                  ...held({
                    kind: ActorKind.TOKEN,
                    id: "tok_2",
                    name: "Local access on hz-1, read-write",
                    localAccess: { account: "mira@hz-1", scope: TokenScope.READ_WRITE },
                  }),
                  id: "alt_2",
                },
                // A token with your own ID, were there one: a token is never you.
                { ...held({ kind: ActorKind.TOKEN, id: mira.id, name: "Mira's deploy token" }), id: "alt_3" },
              ],
            }),
          },
        }),
      );
      const cards = within(await screen.findByRole("region", { name: "Open" })).getAllByRole("article");
      const [named, cli, own] = cards as HTMLElement[];
      expect(named).toHaveTextContent("Acknowledged by Leo Park · 5 min ago");
      expect(named?.querySelector(".alerts-card-by")).not.toBeNull();
      expect(cli).toHaveTextContent("Acknowledged by CLI on hz-1 · 5 min ago");
      expect(within(cli as HTMLElement).getByText("Acknowledged by CLI on hz-1")).toHaveAttribute(
        "title",
        "Local access token, read-write, tok_2, made by mira@hz-1",
      );
      expect(own).toHaveTextContent("Acknowledged by Mira's deploy token · 5 min ago");
      expect(own).not.toHaveTextContent("Acknowledged by you");
      // Not yours to take back, so it offers to take over.
      expect(
        within(own as HTMLElement).getByRole("button", { name: /^Take over from Mira's deploy token/ }),
      ).toBeVisible();
      expect(within(own as HTMLElement).queryByRole("button", { name: /^Take back/ })).toBeNull();
    });
  });

  it("says a role doesn't cover alerts, rules or channels as every page does, not as a load that failed", async () => {
    const { ConnectError, Code } = await import("@connectrpc/connect");
    const refuse = () => {
      throw new ConnectError(
        "this needs the admin role on the install",
        Code.PermissionDenied,
        new Headers({ "Dockwell-Error": "needs_role" }),
      );
    };
    const refused: Api = {
      alerts: { listAlerts: refuse, listAlertRules: refuse, listAlertChannels: refuse, listAlertDeliveries: refuse },
    };
    for (const [path, old] of [
      ["/alerts", "Can't load the alerts"],
      ["/alerts/rules", "Can't load the rules"],
      ["/alerts/channels", "Can't load the channels"],
    ] as const) {
      const page = renderAt(path, api([], refused));
      const why = (await screen.findByText("Your role doesn't cover this")).closest(".dw-callout");
      expect(why).toHaveClass("dw-tone-warning");
      expect(why).toHaveTextContent("Your role doesn't let you do this here. Ask an admin to change your role.");
      expect(screen.queryByText(old)).toBeNull();
      page.unmount();
    }
  });

  it("lists the rules", async () => {
    renderAt("/alerts/rules", api([ops]));
    const table = await screen.findByRole("table", { name: "Alert rules" });
    expect(within(table).getByRole("row", { name: /App down/ })).toHaveTextContent("Every channel");
    expect(within(table).getByRole("row", { name: /Disk above 90%/ })).toHaveTextContent("ops-email");
  });

  it("changes a rule from its row, as a plan, with only the values its condition takes", async () => {
    const user = userEvent.setup();
    const proposeChange = planned();
    renderAt("/alerts/rules", api([ops, phones], { changes: { proposeChange } }));
    const table = await screen.findByRole("table", { name: "Alert rules" });
    await user.click(within(table).getByRole("row", { name: /Disk above 90%/ }));
    const sheet = await screen.findByRole("dialog", { name: "Disk above 90%" });
    expect(within(sheet).queryByText(/dockwell alert-rules/)).toBeNull();
    await user.selectOptions(within(sheet).getByLabelText("When a disk is fuller than"), "80");
    await user.selectOptions(within(sheet).getByLabelText("For"), "10m");
    await user.click(within(sheet).getByRole("radio", { name: "Critical" }));
    await user.selectOptions(within(sheet).getByLabelText("While it lasts, say it again"), "24h");
    // It sends to ops-email alone; phones joins it.
    await user.click(within(sheet).getByRole("switch", { name: "phones" }));
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposeChange).toHaveBeenCalled());
    const edit = proposeChange.mock.calls[0]?.[0].edits[0];
    expect(edit?.resource).toMatchObject({ kind: "alert.rule", name: "disk-full" });
    const spec = edit?.spec?.kind.case === "alertRule" ? edit.spec.kind.value : undefined;
    expect(spec).toMatchObject({
      condition: Condition.DISK_FULL,
      threshold: 80,
      duration: "10m",
      severity: Severity.CRITICAL,
      repeat: "24h",
      channels: ["ops-email", "phones"],
      disabled: false,
    });
  });

  it("leaves a rule's Review plan off, with why, for someone who can't change the install's rules", async () => {
    const user = userEvent.setup();
    renderAt(
      "/alerts/rules",
      api([ops], {
        auth: {
          getAuthState: () =>
            authState({
              user: { ...mira, role: Role.UNSPECIFIED },
              grants: [{ projectId: "prj_1", role: Role.DEVELOPER }],
            }),
        },
      }),
    );
    const table = await screen.findByRole("table", { name: "Alert rules" });
    await user.click(within(table).getByRole("row", { name: /App down/ }));
    const sheet = await screen.findByRole("dialog", { name: "App down" });
    const review = within(sheet).getByRole("button", { name: "Review plan" });
    expect(review).toHaveAttribute("aria-disabled", "true");
    expect(review).not.toHaveAccessibleDescription("");
  });

  it.each([
    ["memory", Condition.MEMORY_HIGH, "When memory in use is over", "90", { threshold: 90 }],
    ["certificate", Condition.CERTIFICATE_EXPIRING, "When it expires within", "14", { threshold: 14 }],
    ["late backup", Condition.BACKUP_LATE, "When a run is late by", "1h", { duration: "1h" }],
  ])("plans a %s rule with no level of its own at the default it shows", async (_, condition, label, shown, sent) => {
    const user = userEvent.setup();
    const proposeChange = planned();
    const bare = create(AlertRuleInfoSchema, { id: "alr_bare", name: "bare", title: "Bare rule", spec: { condition } });
    renderAt(
      "/alerts/rules",
      api([ops], { changes: { proposeChange }, alerts: { listAlertRules: () => ({ rules: [bare] }) } }),
    );
    const table = await screen.findByRole("table", { name: "Alert rules" });
    await user.click(within(table).getByRole("row", { name: /Bare rule/ }));
    const sheet = await screen.findByRole("dialog", { name: "Bare rule" });
    expect(within(sheet).getByLabelText(label)).toHaveValue(shown);
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposeChange).toHaveBeenCalled());
    const spec = proposeChange.mock.calls[0]?.[0].edits[0]?.spec?.kind;
    expect(spec?.case === "alertRule" ? spec.value : undefined).toMatchObject(sent);
  });

  it("turns a rule off, and asks nothing else of one that's off", async () => {
    const user = userEvent.setup();
    const proposeChange = planned();
    renderAt("/alerts/rules", api([ops], { changes: { proposeChange } }));
    const table = await screen.findByRole("table", { name: "Alert rules" });
    await user.click(within(table).getByRole("row", { name: /App down/ }));
    const sheet = await screen.findByRole("dialog", { name: "App down" });
    await user.click(within(sheet).getByRole("switch", { name: "Watch for this" }));
    expect(within(sheet).queryByLabelText("For")).toBeNull();
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposeChange).toHaveBeenCalled());
    const spec = proposeChange.mock.calls[0]?.[0].edits[0]?.spec?.kind;
    expect(spec?.case === "alertRule" && spec.value.disabled).toBe(true);
  });

  it("asks a failed change's rule for no duration or repeat, as it fires once, as the change fails", async () => {
    const user = userEvent.setup();
    const failed = create(AlertRuleInfoSchema, {
      id: "alr_change",
      name: "change-failed",
      title: "A change failed",
      expression: "change.failed",
      spec: { condition: Condition.CHANGE_FAILED, severity: Severity.WARNING },
    });
    renderAt("/alerts/rules", api([ops], { alerts: { listAlertRules: () => ({ rules: [failed] }) } }));
    const table = await screen.findByRole("table", { name: "Alert rules" });
    await user.click(within(table).getByRole("row", { name: /A change failed/ }));
    const sheet = await screen.findByRole("dialog", { name: "A change failed" });
    expect(within(sheet).queryByLabelText("For")).toBeNull();
    expect(within(sheet).queryByLabelText("While it lasts, say it again")).toBeNull();
    expect(within(sheet).getByRole("radio", { name: "Warning" })).toBeChecked();
  });

  it("lists the alerts and the rules on a phone as rows, with no table to cut off", async () => {
    onPhone();
    const first = renderAt(
      "/alerts",
      api([ops], {
        alerts: {
          listAlerts: () => ({
            firing: 1,
            alerts: [
              {
                id: "alt_1",
                title: "web isn't running on hz-1",
                detail: "Its visitors get an error there.",
                ruleName: "app-down",
                severity: Severity.CRITICAL,
                state: AlertState.FIRING,
                openTime: timestampFromDate(NOW),
              },
            ],
          }),
        },
      }),
    );
    const open = await screen.findByRole("region", { name: "Open" });
    expect(screen.queryByRole("table")).toBeNull();
    const alert = within(open).getByRole("article");
    expect(alert).not.toHaveTextContent("Its visitors get an error there.");
    expect(alert).toHaveTextContent("Critical");
    expect(alert).not.toHaveTextContent("app-down");
    first.unmount();

    renderAt("/alerts/rules", api([ops]));
    const rules = await screen.findByRole("list", { name: "Alert rules" });
    expect(screen.queryByRole("table")).toBeNull();
    const down = within(rules).getByText("App down").closest("li") as HTMLElement;
    expect(down).toHaveTextContent("Critical");
    expect(down).toHaveTextContent("Every channel");
  });
});

describe("Email alert channels through a mail connection (#833)", () => {
  const aMailConn = (init: MessageInitShape<typeof ConnectionInfoSchema> = {}) =>
    create(ConnectionInfoSchema, {
      id: "cnx_mail",
      name: "postmark-alerts",
      displayName: "Postmark",
      kind: LinkKind.SMTP,
      host: "smtp.postmarkapp.com",
      port: 587,
      security: SmtpSecurity.STARTTLS,
      sender: "alerts@example.com",
      senderName: "Dockwell",
      reach: ConnectionReach.EVERY,
      ...init,
    } as MessageInitShape<typeof ConnectionInfoSchema>);

  const appMailConn = aMailConn({
    id: "cnx_app_mail",
    name: "resend-app",
    displayName: "Resend",
    host: "smtp.resend.com",
    sender: "notes@example.com",
    senderName: "Notes",
    uses: [
      {
        linkId: "lnk_mail",
        link: "mail",
        environment: "env_1",
        project: "prj_1",
        sets: { SMTP_HOST: LinkPart.HOST, SMTP_PASSWORD: LinkPart.PASSWORD },
        appIds: ["svc_notes"],
        apps: ["notes"],
      },
    ],
  });

  const sharedMailConn = aMailConn({
    id: "cnx_shared_mail",
    name: "shared-mail",
    displayName: "Shared mail",
    host: "smtp.mailgun.org",
    shared: true,
  });

  const heldMailConn = aMailConn({
    id: "cnx_held_mail",
    name: "old-app-mail",
    displayName: "Old app mail",
    host: "smtp-relay.brevo.com",
    held: true,
  });

  const connBacked = aChannel({
    id: "ach_conn",
    name: "ops-mail",
    type: "email",
    target: "ops@example.com",
    rules: 3,
    channel: {
      to: {
        case: "email",
        value: {
          connection: "postmark-alerts",
          from: "Dockwell <alerts@example.com>",
          to: ["ops@example.com"],
        },
      },
    },
  });

  it("shows the full last delivery and its action in the sheet", async () => {
    const user = userEvent.setup();
    const channel = {
      ...connBacked,
      last: create(AlertDeliverySchema, {
        time: timestampFromDate(NOW),
        outcome: {
          code: DeliveryCode.SIGN_IN_REFUSED,
          status: 535,
          connection: "postmark-alerts",
          receiverDetail: "Credentials rejected",
        },
      }),
    };
    renderAt("/alerts/channels", api([channel, ops]));
    const row = await channelRow(/ops-mail/);
    expect(row).toHaveTextContent("Check its user and password.");
    expect(row).not.toHaveTextContent("Credentials rejected");
    await user.click(row);
    const sheet = await screen.findByRole("dialog", { name: "Change ops-mail" });
    const last = within(sheet).getByText("Last sent").closest(".alerts-last-delivery");
    expect(last).toHaveTextContent("Failed");
    expect(last?.querySelector("time")).toHaveAttribute("datetime", NOW.toISOString());
    expect(last?.querySelector("q")).toHaveTextContent("Credentials rejected");
    const fix = within(sheet).getByRole("link", { name: "Open mail connection in a new tab" });
    expect(fix).toHaveAttribute("href", "/connections/postmark-alerts");
    expect(fix).toHaveAttribute("target", "_blank");
  });

  it("keeps draft recipients when opening the failed test's mail connection", async () => {
    const user = userEvent.setup();
    renderAt(
      "/alerts/channels?edit=ops-mail",
      api([connBacked], {
        connections: { listConnections: () => ({ connections: [aMailConn()] }) },
        alerts: {
          testAlertChannel: () => ({
            delivery: {
              outcome: { code: DeliveryCode.SIGN_IN_REFUSED, connection: "postmark-alerts", status: 535 },
            },
          }),
        },
      }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Change ops-mail" });
    const to = within(sheet).getByLabelText("To");
    await user.clear(to);
    await user.type(to, "draft@example.com");
    await user.click(within(sheet).getByRole("button", { name: "Send a test" }));
    const connection = await within(sheet).findByRole("link", { name: "Open mail connection in a new tab" });
    expect(connection).toHaveAttribute("href", "/connections/postmark-alerts");
    expect(connection).toHaveAttribute("target", "_blank");
    await user.click(connection);
    expect(to).toHaveValue("draft@example.com");
    expect(sheet).toBeVisible();
  });

  it.each(["list", "sheet"])("says when a mail connection check stops a test from the %s", async (place) => {
    const user = userEvent.setup();
    renderAt(
      place === "sheet" ? "/alerts/channels?edit=ops-mail" : "/alerts/channels",
      api([connBacked], {
        connections: { listConnections: () => ({ connections: [aMailConn()] }) },
        alerts: {
          testAlertChannel: () => {
            throw new ConnectError("mail connection is shared", Code.InvalidArgument, undefined, [
              {
                desc: AlertDeliveryOutcomeSchema,
                value: create(AlertDeliveryOutcomeSchema, {
                  code: DeliveryCode.CONNECTION_UNUSABLE,
                  reason: DeliveryReason.CONNECTION_SHARED,
                  connection: "postmark-alerts",
                }),
              },
            ]);
          },
        },
      }),
    );
    const button = place === "sheet" ? "Send a test" : "Send a test to ops-mail";
    await user.click(await screen.findByRole("button", { name: button }));
    const title = place === "sheet" ? "Dockwell didn't send it" : "Dockwell didn't send a test to ops-mail";
    expect(await screen.findByText(title)).toBeVisible();
    expect(screen.getByText(/Sharing is turned on for this mail connection/)).toBeVisible();
  });

  it("offers Use the mail connection first, hides inline SMTP fields, tests and plans with connection", async () => {
    const user = userEvent.setup();
    const asked: TestAlertChannelRequest[] = [];
    const proposed = planned();
    const { container } = renderAt(
      "/alerts/channels",
      api([ops], {
        connections: { listConnections: () => ({ connections: [aMailConn()] }) },
        alerts: {
          testAlertChannel: (req) => {
            asked.push(req);
            return { delivery: { ok: true, said: "accepted by smtp.postmarkapp.com" } };
          },
        },
        changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
      }),
    );

    await user.click(await screen.findByRole("button", { name: "Add channel" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a channel" });
    const useMail = await within(sheet).findByRole("radio", { name: /Use the mail connection/ });
    expect(useMail).toBeChecked();
    expect(within(sheet).getByText("Postmark · smtp.postmarkapp.com:587 · STARTTLS")).toBeVisible();
    // Inline SMTP fields stay hidden while a mail connection is picked.
    expect(within(sheet).queryByLabelText("Mail service")).toBeNull();
    expect(within(sheet).queryByLabelText(/^Password/)).toBeNull();
    // From is prefilled from the connection's sender.
    expect(within(sheet).getByLabelText("From")).toHaveValue("Dockwell <alerts@example.com>");

    await user.type(within(sheet).getByLabelText("To"), "ops@example.com");
    await user.click(within(sheet).getByRole("button", { name: "Send a test" }));
    expect(await within(sheet).findByText("The test arrived")).toBeVisible();
    expect(asked[0]?.channel?.to).toMatchObject({
      case: "email",
      value: {
        connection: "postmark-alerts",
        from: "Dockwell <alerts@example.com>",
        to: ["ops@example.com"],
        host: "",
        port: 0,
      },
    });
    await expectAccessible(container);

    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]?.spec?.kind).toMatchObject({
      case: "alertChannel",
      value: {
        to: {
          case: "email",
          value: {
            connection: "postmark-alerts",
            from: "Dockwell <alerts@example.com>",
            to: ["ops@example.com"],
          },
        },
      },
    });
  });

  it("switches to Another server one step away to enter inline SMTP settings", async () => {
    const user = userEvent.setup();
    renderAt(
      "/alerts/channels",
      api([ops], {
        connections: { listConnections: () => ({ connections: [aMailConn()] }) },
      }),
    );

    await user.click(await screen.findByRole("button", { name: "Add channel" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a channel" });
    await within(sheet).findByRole("radio", { name: /Use the mail connection/ });
    await user.click(within(sheet).getByRole("radio", { name: /Another server/ }));
    expect(within(sheet).getByLabelText("Mail service")).toBeVisible();
    expect(within(sheet).getByLabelText(/^Password/)).toBeVisible();
  });

  it("disables app-serving, shared, and held mail connections with why and their way out", async () => {
    const user = userEvent.setup();
    const { container } = renderAt(
      "/alerts/channels",
      api([ops], {
        connections: {
          listConnections: () => ({ connections: [appMailConn, sharedMailConn, heldMailConn] }),
        },
      }),
    );

    await user.click(await screen.findByRole("button", { name: "Add channel" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a channel" });
    const appRadio = await within(sheet).findByRole("radio", { name: /Use Resend \(smtp\.resend\.com\)/ });
    expect(appRadio).toBeDisabled();
    expect(within(sheet).getByText("Serves notes, which could send mail as the alert sender")).toBeVisible();

    const sharedRadio = within(sheet).getByRole("radio", { name: /Use Shared mail \(smtp\.mailgun\.org\)/ });
    expect(sharedRadio).toBeDisabled();
    expect(within(sheet).getByText("Shared for apps, which could send mail as the alert sender")).toBeVisible();

    const heldRadio = within(sheet).getByRole("radio", { name: /Use Old app mail \(smtp-relay\.brevo\.com\)/ });
    expect(heldRadio).toBeDisabled();
    expect(within(sheet).getByText("An app received this connection's password")).toBeVisible();

    // With no usable mail connection, Another server is picked by default.
    expect(within(sheet).getByRole("radio", { name: /Another server/ })).toBeChecked();
    await expectAccessible(container);

    // New connection from it opens MailConnectionSheet prefilled with host/port/security and empty credentials.
    const newButtons = within(sheet).getAllByRole("button", { name: "New connection from it" });
    await user.click(newButtons[0] as HTMLElement);
    const newConn = await screen.findByRole("dialog", { name: "Add a connection" });
    expect(within(newConn).getByLabelText("API key")).toHaveValue("");
    await user.click(within(newConn).getByRole("button", { name: "Cancel" }));

    // Paste a password made for alerts opens MailConnectionSheet in rotation mode for the held connection.
    await user.click(within(sheet).getByRole("button", { name: "Paste a password made for alerts" }));
    const rotateConn = await screen.findByRole("dialog", { name: "Connection old-app-mail" });
    expect(
      within(rotateConn).getByText(
        "Paste a password made for alerts alone, and revoke the one the app had at your provider",
      ),
    ).toBeVisible();
    expect(within(rotateConn).getByLabelText("Password")).not.toHaveAttribute("placeholder");
  });

  it("shows the connection by name with a link on the channel row, phone row, and edit sheet", async () => {
    const user = userEvent.setup();
    const first = renderAt(
      "/alerts/channels",
      api([connBacked], {
        connections: { listConnections: () => ({ connections: [aMailConn()] }) },
      }),
    );

    const row = await channelRow(/ops-mail/);
    const rowLink = within(row).getByRole("link", { name: "postmark-alerts" });
    expect(rowLink).toHaveAttribute("href", "/connections/postmark-alerts");
    await expectAccessible(first.container);

    await user.click(row);
    const sheet = await screen.findByRole("dialog", { name: "Change ops-mail" });
    const sheetLink = within(sheet).getByRole("link", { name: "postmark-alerts" });
    expect(sheetLink).toHaveAttribute("href", "/connections/postmark-alerts");
    expect(within(sheet).getByRole("radio", { name: /Use the mail connection/ })).toBeChecked();
    first.unmount();

    onPhone();
    const mobile = renderAt(
      "/alerts/channels",
      api([connBacked], {
        connections: { listConnections: () => ({ connections: [aMailConn()] }) },
      }),
    );
    const phoneLink = await screen.findByRole("link", { name: /postmark-alerts/ });
    expect(phoneLink).toHaveAttribute("href", "/connections/postmark-alerts");
    await expectAccessible(mobile.container);
  });

  it("renders the mail connection picker in Chinese", async () => {
    const user = userEvent.setup();
    await activateLocale("zh-CN");
    try {
      renderAt(
        "/alerts/channels",
        api([ops], {
          connections: { listConnections: () => ({ connections: [aMailConn(), appMailConn, heldMailConn] }) },
        }),
      );
      await user.click(await screen.findByRole("button", { name: "添加渠道" }));
      const sheet = await screen.findByRole("dialog", { name: "添加渠道" });
      expect(await within(sheet).findByRole("radio", { name: /使用邮件连接/ })).toBeChecked();
      expect(within(sheet).getByRole("radio", { name: /其他邮件服务器/ })).toBeVisible();
      expect(within(sheet).getByRole("button", { name: "基于此新建连接" })).toBeVisible();
      expect(within(sheet).getByRole("button", { name: "粘贴专用于告警的密码" })).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });
});
