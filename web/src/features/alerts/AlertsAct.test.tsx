// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  type AlertChannelInfo,
  AlertChannelInfoSchema,
  AlertRuleInfoSchema,
  AlertState,
  ChangeSchema,
  ChangeState,
  AlertRule_Condition as Condition,
  DnsMoveDetailCode,
  DnsMovePhase,
  DnsProviderMoveAction,
  type ProposeChangeRequest,
  AlertRule_Severity as Severity,
  type WatchChangeResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { anApp, ENV } from "../../test/apps";
import { type Api, feed, onPhone, renderAt } from "../../test/render";

const NOW = new Date();

function aChannel(init: MessageInitShape<typeof AlertChannelInfoSchema>): AlertChannelInfo {
  return create(AlertChannelInfoSchema, init);
}

/** The only channel, whose every message fails. */
const failing = aChannel({
  id: "ach_ops",
  name: "ops-email",
  type: "email",
  target: "ops@example.com",
  rules: 3,
  channel: { to: { case: "email", value: { host: "smtp.example.com", port: 587, to: ["ops@example.com"] } } },
  last: {
    time: timestampFromDate(NOW),
    ok: false,
    said: "dial tcp: no such host",
    about: "web is down",
    channel: "ops-email",
  },
});

const working = aChannel({
  id: "ach_hook",
  name: "ops-hook",
  type: "webhook",
  target: "hooks.example.com",
  rules: 3,
  channel: { to: { case: "webhook", value: {} } },
  last: { time: timestampFromDate(NOW), ok: true, said: "202 Accepted", about: "web is down", channel: "ops-hook" },
});

const rules = [
  create(AlertRuleInfoSchema, {
    id: "alr_disk",
    name: "disk-full",
    title: "Disk above 90%",
    expression: "disk.percent > 90",
    spec: { condition: Condition.DISK_FULL, threshold: 90, severity: Severity.WARNING },
  }),
  create(AlertRuleInfoSchema, {
    id: "alr_disk2",
    name: "disk-nearly-full",
    title: "Disk above 90%",
    expression: "disk.percent > 90",
    spec: { condition: Condition.DISK_FULL, threshold: 90, severity: Severity.CRITICAL },
  }),
  create(AlertRuleInfoSchema, {
    id: "alr_down",
    name: "app-down",
    title: "App down",
    expression: "app.health == down",
    spec: { condition: Condition.SERVICE_DOWN, duration: "5m", severity: Severity.CRITICAL },
  }),
];

function api(channels: AlertChannelInfo[], more: Api = {}): Api {
  return {
    ...more,
    alerts: {
      listAlertChannels: () => ({ channels }),
      listAlertRules: () => ({ rules }),
      listAlerts: () => ({}),
      listAlertDeliveries: () => ({ deliveries: [] }),
      ...more.alerts,
    },
  };
}

function planned() {
  return vi.fn((req: ProposeChangeRequest) => {
    void req;
    return { change: create(ChangeSchema, { id: "chg_1", state: ChangeState.PLANNED, plan: { fingerprint: "abc" } }) };
  });
}

describe("alerts that reach no one (#794)", () => {
  it("says so once, above every tab, with a test and the way to the channel", async () => {
    const user = userEvent.setup();
    const tested: string[] = [];
    const { container } = renderAt(
      "/alerts",
      api([failing], {
        alerts: {
          testAlertChannel: (req) => {
            tested.push(req.name);
            return { delivery: { ok: false, said: "dial tcp: no such host", channel: req.name } };
          },
        },
      }),
    );
    expect(await screen.findByText("Alerts aren't reaching anyone")).toBeVisible();
    expect(
      screen.getByText("Dockwell couldn't reach the receiver. Check its address and whether it's online."),
    ).toBeVisible();
    expect(screen.getByRole("link", { name: "ops-email" })).toHaveAttribute("href", "/alerts/channels?edit=ops-email");
    expect(container.querySelector("q")).toBeNull();
    // The page's lead says it too, not "sent to 1 channel".
    expect(container.querySelector(".page-lead")).toHaveTextContent("reaching no channel");
    await user.click(screen.getByRole("button", { name: "Send test" }));
    await waitFor(() => expect(tested).toEqual(["ops-email"]));
    expect(screen.getByRole("link", { name: "Edit channel" })).toHaveAttribute(
      "href",
      "/alerts/channels?edit=ops-email",
    );
    await expectAccessible(container);
  });

  it("says nothing where a channel still takes them, and counts the one failing", async () => {
    const { container } = renderAt("/alerts", api([failing, working]));
    await waitFor(() => expect(container.querySelector(".page-lead")).toHaveTextContent("1 channel failing"));
    expect(screen.queryByText("Alerts aren't reaching anyone")).toBeNull();
  });

  it("opens the channel a link names", async () => {
    renderAt("/alerts/channels?edit=ops-email", api([failing]));
    expect(await screen.findByRole("dialog", { name: "Change ops-email" })).toBeVisible();
  });

  it("closes a channel's sheet with Cancel", async () => {
    const user = userEvent.setup();
    renderAt("/alerts/channels?edit=ops-email", api([failing]));
    const sheet = await screen.findByRole("dialog", { name: "Change ops-email" });
    await user.click(within(sheet).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Change ops-email" })).toBeNull());
  });
});

describe("a new rule (#794)", () => {
  it("plans a rule from what it watches for, on its condition's defaults, under a free name", async () => {
    const user = userEvent.setup();
    const proposed = planned();
    renderAt(
      "/alerts/rules",
      api([working], { changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream } }),
    );
    await user.click(await screen.findByRole("button", { name: "New rule" }));
    const sheet = await screen.findByRole("dialog", { name: "New rule" });
    await user.selectOptions(within(sheet).getByLabelText("Watch for"), "Memory runs high");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    const edit = proposed.mock.calls[0]?.[0].edits[0];
    expect(edit?.resource?.name).toBe("memory-high");
    expect(edit?.spec?.kind.case === "alertRule" && edit.spec.kind.value).toMatchObject({
      condition: Condition.MEMORY_HIGH,
      threshold: 90,
      disabled: false,
    });
  });

  it("says when a rule watches for what another does, as a hint that never blocks", async () => {
    const user = userEvent.setup();
    const proposed = planned();
    renderAt(
      "/alerts/rules",
      api([working], { changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream } }),
    );
    // The list marks the pair, each with the other's name.
    const table = await screen.findByRole("table", { name: "Alert rules" });
    expect(within(table).getByText("Same as disk-nearly-full")).toBeVisible();
    expect(within(table).getByText("Same as disk-full")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "New rule" }));
    const sheet = await screen.findByRole("dialog", { name: "New rule" });
    await user.selectOptions(within(sheet).getByLabelText("Watch for"), "A disk fills up");
    expect(within(sheet).getByRole("status")).toHaveTextContent("Same as disk-full, which watches for this already");
    // A free name beside the one taken, and the plan goes ahead.
    expect(sheet).toHaveTextContent("disk-full-2");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed.mock.calls[0]?.[0].edits[0]?.resource?.name).toBe("disk-full-2"));
  });

  it("offers New rule in a phone's header", async () => {
    onPhone();
    renderAt("/alerts/rules", api([working]));
    expect(await screen.findByRole("button", { name: "New rule" })).toHaveClass("mobile-header-button");
  });
});

describe("a new uptime check (#794)", () => {
  it("offers the routed domains no check watches, with another address a step away", async () => {
    const user = userEvent.setup();
    const proposed = planned();
    renderAt(
      "/alerts/checks",
      api([working], {
        alerts: {
          listAlertChecks: () => ({
            checks: [{ id: "achk_1", name: "docs-example-com", spec: { address: "https://docs.example.com/" } }],
          }),
        },
        domains: {
          listDomains: () => ({
            domains: [
              { name: "shop.example.com", url: "https://shop.example.com", environmentId: "env_prod", routes: [] },
              { name: "docs.example.com", url: "https://docs.example.com", environmentId: "env_prod", routes: [] },
            ],
          }),
        },
        changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
      }),
    );
    await user.click(await screen.findByRole("button", { name: "New uptime check" }));
    const sheet = await screen.findByRole("dialog", { name: "New uptime check" });
    const address = await within(sheet).findByRole("combobox", { name: "Address" });
    expect(address).toHaveValue("https://shop.example.com");
    // The domain already watched isn't offered.
    expect(within(address).queryByRole("option", { name: "https://docs.example.com" })).toBeNull();
    expect(within(sheet).queryByRole("textbox", { name: "Another address" })).toBeNull();
    await user.selectOptions(address, "Another address");
    expect(within(sheet).getByRole("textbox", { name: "Another address" })).toBeVisible();
    await user.selectOptions(address, "https://shop.example.com");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    const edit = proposed.mock.calls[0]?.[0].edits[0];
    expect(edit?.spec?.kind.case === "alertCheck" && edit.spec.kind.value.address).toBe("https://shop.example.com");
  });
});

describe("what an alert asks you to do (#794)", () => {
  const firing = (more: object) => ({
    id: "alt_1",
    ruleName: "app-down",
    severity: Severity.CRITICAL,
    state: AlertState.FIRING,
    openTime: timestampFromDate(NOW),
    sentTime: timestampFromDate(NOW),
    ...more,
  });
  const site = {
    domains: {
      listDomains: () => ({
        domains: [
          {
            name: "shop.example.com",
            url: "https://shop.example.com",
            environmentId: ENV,
            routes: [{ name: "shop-example-com", service: "web", path: "" }],
          },
        ],
      }),
    },
    services: { listServices: () => ({ services: [anApp("web", "nginx:1.27")] }) },
  };

  it("opens an app's site and its logs where it's down, and says when nothing reached anyone", async () => {
    renderAt(
      "/alerts",
      api([working], {
        ...site,
        alerts: {
          listAlerts: () => ({
            firing: 1,
            alerts: [
              firing({
                condition: Condition.SERVICE_DOWN,
                subjectId: "svc_web",
                subjectName: "web",
                detail: "Check what serves it, then its logs.",
                undelivered: true,
              }),
            ],
          }),
        },
      }),
    );
    const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
    expect(await within(card).findByRole("link", { name: "Open the site" })).toHaveAttribute(
      "href",
      "https://shop.example.com",
    );
    expect(within(card).getByRole("link", { name: "Its logs" })).toHaveAttribute("href", "/apps/svc_web/logs");
    expect(card).not.toHaveTextContent("Check what serves it");
    expect(card).toHaveTextContent("Failed to send");
  });

  it("opens the site an uptime check watches, the logs of the app behind it, and the check", async () => {
    renderAt(
      "/alerts",
      api([working], {
        ...site,
        alerts: {
          listAlertChecks: () => ({
            checks: [{ id: "achk_shop", name: "shop-example-com", spec: { address: "https://shop.example.com/" } }],
          }),
          listAlerts: () => ({
            firing: 1,
            alerts: [firing({ condition: Condition.CHECK_DOWN, subjectId: "achk_shop", where: "shop.example.com" })],
          }),
        },
      }),
    );
    const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
    expect(await within(card).findByRole("link", { name: "Its logs" })).toHaveAttribute("href", "/apps/svc_web/logs");
    expect(within(card).getByRole("link", { name: "Open the site" })).toHaveAttribute(
      "href",
      "https://shop.example.com/",
    );
    expect(within(card).getByRole("link", { name: "Its uptime check" })).toHaveAttribute("href", "/alerts/checks");
  });

  it("offers one-click Resume writes without standby on a synchronous failover stall alert", async () => {
    const user = userEvent.setup();
    const configureDatabaseFailover = vi.fn(() => ({
      change: create(ChangeSchema, { id: "chg_resume_1", state: ChangeState.PLANNED, plan: { fingerprint: "abc" } }),
    }));
    renderAt(
      "/alerts",
      api([working], {
        databases: { configureDatabaseFailover },
        alerts: {
          listAlerts: () => ({
            firing: 1,
            alerts: [
              firing({
                ruleName: "database-failover",
                condition: Condition.DATABASE_FAILOVER,
                variant: "failover_sync_stalled",
                subjectId: "svc_orders",
                subjectName: "orders",
                serverId: "srv_2",
                serverName: "db-2",
                where: "db-1",
              }),
            ],
          }),
        },
      }),
    );
    const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
    const resume = await within(card).findByRole("button", { name: "Resume writes without standby" });
    expect(within(card).getByRole("link", { name: "Open the database" })).toHaveAttribute(
      "href",
      "/databases/svc_orders",
    );
    expect(within(card).getByRole("link", { name: "Open the server" })).toHaveAttribute("href", "/servers/srv_2");
    await user.click(resume);
    await waitFor(() => expect(configureDatabaseFailover).toHaveBeenCalledTimes(1));
    expect(configureDatabaseFailover).toHaveBeenCalledWith(
      expect.objectContaining({ id: "svc_orders", enabled: false }),
      expect.anything(),
    );
  });

  // ADR 0138, section 8: a move's alert resumes or cancels it, as its Traffic path offers now.
  describe("a DNS move's alerts", () => {
    const moving = (move: object) => ({
      getTrafficPath: () => ({
        path: {
          domain: "app.example.com",
          environmentId: ENV,
          dnsMove: {
            phase: DnsMovePhase.DUAL_PUBLISHED,
            fromProvider: "cloudflare",
            fromProviderKind: "cloudflare",
            toProvider: "hetzner",
            toProviderKind: "hetzner",
            ...move,
          },
        },
      }),
      planDnsProviderMove: vi.fn(() => ({
        change: create(ChangeSchema, { id: "chg_move", state: ChangeState.PLANNED, plan: { fingerprint: "abc" } }),
      })),
    });

    it("copies the nameservers of a move that waits on the registrar, or cancels it", async () => {
      const user = userEvent.setup();
      const domains = moving({
        expectedNameservers: ["hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"],
        canCancel: true,
      });
      renderAt(
        "/alerts",
        api([working], {
          domains,
          alerts: {
            listAlerts: () => ({
              firing: 1,
              alerts: [
                firing({
                  ruleName: "dns-move-stalled",
                  severity: Severity.WARNING,
                  condition: Condition.DNS_MOVE_STALLED,
                  variant: "dns_move_nameservers",
                  subjectId: "app.example.com",
                  subjectName: "app.example.com",
                  where: "Hetzner",
                }),
              ],
            }),
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(card).toHaveTextContent("app.example.com waits for its nameservers to point at Hetzner");
      expect(card).toHaveTextContent(
        "Every record is ready at Hetzner, and the registrar still points at the old provider.",
      );
      expect(await within(card).findByRole("button", { name: "Copy nameservers" })).toBeVisible();
      expect(within(card).getByRole("button", { name: "Check again" })).toBeVisible();
      expect(within(card).queryByRole("button", { name: "Finish move" })).toBeNull();
      expect(within(card).getByRole("link", { name: "Open Traffic path" })).toHaveAttribute(
        "href",
        "/domains?traffic=app.example.com",
      );
      await user.click(within(card).getByRole("button", { name: "Cancel move" }));
      await waitFor(() => expect(domains.planDnsProviderMove).toHaveBeenCalledTimes(1));
      expect(domains.planDnsProviderMove).toHaveBeenCalledWith(
        expect.objectContaining({ domain: "app.example.com", action: DnsProviderMoveAction.CANCEL }),
        expect.anything(),
      );
    });

    it("says no nameserver answers, and opens DNS connections where a provider can't be read", async () => {
      const domains = moving({ phase: DnsMovePhase.PLANNED, toUnreadable: true });
      renderAt(
        "/alerts",
        api([working], {
          domains,
          alerts: {
            listAlerts: () => ({
              firing: 1,
              alerts: [
                firing({
                  ruleName: "dns-move-coverage",
                  condition: Condition.DNS_MOVE_COVERAGE,
                  variant: "dns_move_source_gap",
                  subjectId: "app.example.com",
                  subjectName: "app.example.com",
                  where: "Cloudflare",
                }),
              ],
            }),
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(card).toHaveTextContent("Cloudflare doesn't answer for app.example.com");
      expect(card).toHaveTextContent("Visitors public DNS sends to Cloudflare get no answer for app.example.com.");
      expect(await within(card).findByRole("link", { name: "Open DNS connections" })).toHaveAttribute(
        "href",
        "/settings/integrations#integrations-dns",
      );
    });

    it("says where the registrar names neither provider, with the nameservers to set", async () => {
      const domains = moving({
        detailCode: DnsMoveDetailCode.DELEGATION_OTHER,
        expectedNameservers: ["hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"],
      });
      renderAt(
        "/alerts",
        api([working], {
          domains,
          alerts: {
            listAlerts: () => ({
              firing: 1,
              alerts: [
                firing({
                  ruleName: "dns-move-coverage",
                  condition: Condition.DNS_MOVE_COVERAGE,
                  variant: "dns_move_other_gap",
                  subjectId: "app.example.com",
                  subjectName: "app.example.com",
                  where: "the nameservers the registrar names",
                }),
              ],
            }),
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(card).toHaveTextContent(
        "Public DNS sends app.example.com's visitors to nameservers that don't answer for it",
      );
      expect(card).toHaveTextContent(
        "Visitors get no answer for app.example.com until the registrar names a provider that holds it.",
      );
      expect(await within(card).findByRole("button", { name: "Copy nameservers" })).toBeVisible();
    });

    it("releases DNS management again where a release didn't finish", async () => {
      const user = userEvent.setup();
      const domains = moving({ phase: DnsMovePhase.RELEASING });
      renderAt(
        "/alerts",
        api([working], {
          domains,
          alerts: {
            listAlerts: () => ({
              firing: 1,
              alerts: [
                firing({
                  ruleName: "dns-move-stalled",
                  severity: Severity.WARNING,
                  condition: Condition.DNS_MOVE_STALLED,
                  variant: "dns_move_release",
                  subjectId: "app.example.com",
                  subjectName: "app.example.com",
                  where: "Hetzner",
                }),
              ],
            }),
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(card).toHaveTextContent("Releasing app.example.com's DNS management didn't finish");
      expect(card).toHaveTextContent("Dockwell still holds its records at both providers, and route edits wait.");
      await user.click(await within(card).findByRole("button", { name: "Release DNS management" }));
      await waitFor(() => expect(domains.planDnsProviderMove).toHaveBeenCalledTimes(1));
      expect(domains.planDnsProviderMove).toHaveBeenCalledWith(
        expect.objectContaining({ domain: "app.example.com", action: DnsProviderMoveAction.RELEASE }),
        expect.anything(),
      );
    });

    it("names a provider that answers in part, and finishes a move that can", async () => {
      const user = userEvent.setup();
      const domains = moving({ phase: DnsMovePhase.VERIFIED, canFinish: true });
      renderAt(
        "/alerts",
        api([working], {
          domains,
          alerts: {
            listAlerts: () => ({
              firing: 1,
              alerts: [
                firing({
                  ruleName: "dns-move-partial",
                  severity: Severity.WARNING,
                  condition: Condition.DNS_MOVE_PARTIAL,
                  variant: "dns_move_source_partial",
                  subjectId: "app.example.com",
                  subjectName: "app.example.com",
                  serverId: "srv_1",
                  serverName: "hz-1",
                  where: "Cloudflare",
                }),
              ],
            }),
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(card).toHaveTextContent("Cloudflare doesn't answer for app.example.com on hz-1");
      expect(card).toHaveTextContent("Some visitors public DNS sends to Cloudflare may not reach app.example.com.");
      expect(within(card).queryByRole("button", { name: "Copy nameservers" })).toBeNull();
      await user.click(await within(card).findByRole("button", { name: "Finish move" }));
      await waitFor(() => expect(domains.planDnsProviderMove).toHaveBeenCalledTimes(1));
      expect(domains.planDnsProviderMove).toHaveBeenCalledWith(
        expect.objectContaining({ domain: "app.example.com", action: DnsProviderMoveAction.FINISH }),
        expect.anything(),
      );
    });

    it("finishes a zone move batch from its aggregated stall alert and links to the zone batch view (Z10)", async () => {
      const user = userEvent.setup();
      const batch = {
        id: "dmb_alert",
        zone: "example.com",
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
        phase: DnsMovePhase.VERIFIED,
        canFinish: true,
        canAct: true,
        members: [
          { domain: "app.example.com", phase: DnsMovePhase.VERIFIED, canFinish: true },
          { domain: "api.example.com", phase: DnsMovePhase.VERIFIED, oneServer: true, canFinish: true },
        ],
      };
      const domains = {
        ...moving({
          phase: DnsMovePhase.VERIFIED,
          canFinish: true,
          batch,
        }),
        listTrafficPaths: () => ({ moveBatches: [batch] }),
      };
      renderAt(
        "/alerts",
        api([working], {
          domains,
          alerts: {
            listAlerts: () => ({
              firing: 1,
              alerts: [
                firing({
                  ruleName: "dns-move-stalled",
                  severity: Severity.WARNING,
                  condition: Condition.DNS_MOVE_STALLED,
                  variant: "dns_move_finish",
                  subjectId: "dmb_alert",
                  subjectName: "example.com",
                  where: "Hetzner",
                }),
              ],
            }),
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(within(card).getByRole("link", { name: "Open zone move" })).toHaveAttribute(
        "href",
        "/domains?batch=dmb_alert",
      );
      await user.click(await within(card).findByRole("button", { name: "Finish move" }));
      await waitFor(() => expect(domains.planDnsProviderMove).toHaveBeenCalledTimes(1));
      expect(domains.planDnsProviderMove).toHaveBeenCalledWith(
        expect.objectContaining({
          domain: "app.example.com",
          action: DnsProviderMoveAction.FINISH,
          zoneBatch: true,
          batchId: "dmb_alert",
        }),
        expect.anything(),
      );
    });

    it("holds Copy nameservers on a batch alert with unjoined domains and offers Add instead (Z1, Z10)", async () => {
      const user = userEvent.setup();
      const batch = {
        id: "dmb_unjoined",
        zone: "example.com",
        fromProvider: "cloudflare",
        fromProviderKind: "cloudflare",
        toProvider: "hetzner",
        toProviderKind: "hetzner",
        phase: DnsMovePhase.DUAL_PUBLISHED,
        canAct: true,
        canJoin: true,
        joinableUnjoined: 1,
        unjoinedDomains: ["blog.example.com"],
        members: [{ domain: "app.example.com", phase: DnsMovePhase.DUAL_PUBLISHED }],
      };
      const domains = {
        ...moving({ phase: DnsMovePhase.DUAL_PUBLISHED, batch }),
        listTrafficPaths: () => ({ moveBatches: [batch] }),
      };
      renderAt(
        "/alerts",
        api([working], {
          domains,
          alerts: {
            listAlerts: () => ({
              firing: 1,
              alerts: [
                firing({
                  ruleName: "dns-move-stalled",
                  severity: Severity.WARNING,
                  condition: Condition.DNS_MOVE_STALLED,
                  variant: "dns_move_unjoined",
                  subjectId: "dmb_unjoined",
                  subjectName: "example.com",
                  where: "Hetzner",
                }),
              ],
            }),
          },
        }),
      );
      const card = within(await screen.findByRole("region", { name: "Open" })).getByRole("article");
      expect(within(card).queryByRole("button", { name: "Copy nameservers" })).not.toBeInTheDocument();
      expect(within(card).getByRole("link", { name: "Open zone move" })).toHaveAttribute(
        "href",
        "/domains?batch=dmb_unjoined",
      );
      await user.click(await within(card).findByRole("button", { name: "Add 1 domain to move" }));
      await waitFor(() => expect(domains.planDnsProviderMove).toHaveBeenCalledTimes(1));
      expect(domains.planDnsProviderMove).toHaveBeenCalledWith(
        expect.objectContaining({
          domain: "app.example.com",
          action: DnsProviderMoveAction.JOIN_BATCH,
          zoneBatch: true,
          batchId: "dmb_unjoined",
        }),
        expect.anything(),
      );
    });

    // V2 + V3: Compromised-server alerts on a released (manual-DNS) route show an
    // honest title (never claiming no ingress server when remaining servers exist),
    // state the detach billing/cleanup status and public DNS resolution check, and
    // offer Review entry removal directly on the detached alert card.
    it("renders manual-DNS compromised-server alerts with Review entry removal on detach (V2, V3)", async () => {
      const user = userEvent.setup();
      const planFleetEntry = vi.fn(() => ({
        change: create(ChangeSchema, { id: "chg_rm_entry", state: ChangeState.PLANNED, plan: { fingerprint: "rm" } }),
      }));
      renderAt(
        "/alerts",
        api([working], {
          changes: { planFleetEntry },
          alerts: {
            listAlerts: () => ({
              firing: 2,
              alerts: [
                firing({
                  id: "alt_detached",
                  ruleName: "Hetzner Cloud entry health",
                  severity: Severity.CRITICAL,
                  variant: "cloud_entry_manual_detached",
                  subjectName: "detach.example.com",
                  where: "198.51.100.8, 203.0.113.10",
                  serverName: "198.51.100.20",
                }),
                firing({
                  id: "alt_removed",
                  ruleName: "Hetzner Cloud entry health",
                  severity: Severity.CRITICAL,
                  variant: "cloud_entry_manual_removed",
                  subjectName: "removed.example.com",
                  where: "198.51.100.9, 203.0.113.10",
                  serverName: "198.51.100.20",
                }),
              ],
            }),
          },
        }),
      );
      const openRegion = await screen.findByRole("region", { name: "Open" });
      const cards = within(openRegion).getAllByRole("article");
      expect(cards).toHaveLength(2);
      const [detached, removed] = cards;
      if (!detached || !removed) throw new Error("expected two manual-DNS alert cards");

      expect(
        within(detached).getByText("detach.example.com's DNS points at a Hetzner Cloud entry with no servers"),
      ).toBeVisible();
      expect(within(detached).queryByText(/has no ingress server/)).not.toBeInTheDocument();
      expect(within(detached).queryByText(/Dockwell withdrew the entry/)).not.toBeInTheDocument();
      expect(within(detached).getByText(/keeps billing until you review its removal/)).toBeVisible();
      expect(within(detached).getByText(/198\.51\.100\.20/)).toBeVisible();
      expect(within(detached).getByText(/1\.1\.1\.1, 8\.8\.8\.8, 9\.9\.9\.9/)).toBeVisible();
      expect(within(detached).getByRole("link", { name: "Open Traffic path" })).toHaveAttribute(
        "href",
        "/domains?traffic=detach.example.com",
      );
      await user.click(within(detached).getByRole("button", { name: "Review entry removal" }));
      await waitFor(() => expect(planFleetEntry).toHaveBeenCalledTimes(1));
      expect(planFleetEntry).toHaveBeenCalledWith(
        expect.objectContaining({ domain: "detach.example.com", remove: true }),
        expect.anything(),
      );

      expect(
        within(removed).getByText("removed.example.com's DNS may still point at the removed Hetzner Cloud entry"),
      ).toBeVisible();
      expect(within(removed).queryByRole("button", { name: "Review entry removal" })).not.toBeInTheDocument();
      expect(
        within(removed).getByText(
          /removed the Hetzner Cloud entry, but DNS for removed\.example\.com is managed outside Dockwell, so update its records by hand to point at 198\.51\.100\.20/,
        ),
      ).toBeVisible();
    });
  });
});
