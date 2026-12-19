// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  ChangeSchema,
  ChangeState,
  type CheckDnsProviderRequest,
  DnsProviderInfoSchema,
  DnsProviderState,
  DnsScopeCheck_State,
  type ProposeChangeRequest,
  TrafficEntrySchema,
  type WatchChangeResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { feed, renderAt, renderWithApi } from "../../test/render";
import { GuardedIssues, route53Policy } from "./GuardedDns";

function planned() {
  return vi.fn((req: ProposeChangeRequest) => {
    void req;
    return {
      change: create(ChangeSchema, { id: "chg_dns", state: ChangeState.PLANNED, plan: { fingerprint: "abc" } }),
    };
  });
}

const { HAS, LACKS, UNKNOWN } = DnsScopeCheck_State;

/** A guarded REST provider as the control plane checks it: a listing first, then probes. */
function rest(checks: CheckDnsProviderRequest[], opts: { listed?: boolean; deleteRight?: DnsScopeCheck_State } = {}) {
  return (req: CheckDnsProviderRequest) => {
    checks.push(req);
    if (req.apiToken === "wrong") return { state: DnsProviderState.REFUSED, detail: "doesn't take this token" };
    if (req.apiToken === "spent") {
      return {
        state: DnsProviderState.UNREACHABLE,
        detail: "deSEC refused the request: too many requests for this account. Dockwell tries again at 16:09 UTC",
      };
    }
    if (req.zones.length === 0) {
      return opts.listed === false
        ? { state: DnsProviderState.REACHES, detail: "the provider doesn't list domains for this token" }
        : { state: DnsProviderState.REACHES, reaches: ["example.com", "example.org"] };
    }
    return {
      state: DnsProviderState.REACHES,
      reaches: req.zones,
      makesTokens: req.apiToken === "manager",
      zones: req.zones.map((zone) => ({ zone, minimumTtl: req.provider === "desec" ? 3600 : 30 })),
      scope: req.zones.flatMap((zone) => [
        { zone, type: "TXT", operation: "read", nameScope: "apex", state: HAS },
        { zone, type: "TXT", operation: "add", nameScope: "random", state: HAS },
        { zone, type: "TXT", operation: "delete", nameScope: "random", state: opts.deleteRight ?? HAS },
        { zone, type: "A", operation: "add", nameScope: "host", state: req.provider === "desec" ? UNKNOWN : HAS },
      ]),
    };
  };
}

describe("deSEC and DigitalOcean", () => {
  it("connects deSEC from its card: lists domains, proves a TXT write, and says the TTL floor", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    const proposed = planned();
    const { container } = renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: { listDnsProviders: () => ({ providers: [] }), checkDnsProvider: rest(checks) },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    const card = await screen.findByRole("article", { name: "More DNS providers" });
    expect(card).toHaveTextContent("Not connected");
    await user.click(within(card).getByRole("button", { name: "Connect deSEC" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect deSEC" });
    expect(sheet).toHaveTextContent("Restricted to A, AAAA and TXT writes in its domains, without token management.");
    expect(within(sheet).getByRole("link", { name: "Make a token at deSEC" })).toHaveAttribute(
      "href",
      "https://desec.io/tokens",
    );
    const review = within(sheet).getByRole("button", { name: "Review plan" });
    await user.type(within(sheet).getByLabelText("API token"), "wrong");
    expect(await within(sheet).findByText("Wrong token", {}, { timeout: 3000 })).toBeVisible();
    await user.clear(within(sheet).getByLabelText("API token"));
    await user.type(within(sheet).getByLabelText("API token"), "spent");
    expect(await within(sheet).findByText("Out of requests at deSEC", {}, { timeout: 3000 })).toBeVisible();
    expect(sheet).toHaveTextContent("Dockwell tries again at 16:09 UTC");
    expect(review).toBeDisabled();
    await user.clear(within(sheet).getByLabelText("API token"));
    await user.type(within(sheet).getByLabelText("API token"), "right");
    expect(await within(sheet).findByText("Token works · pick its zones", {}, { timeout: 5000 })).toBeVisible();
    expect(review).toBeDisabled();
    await user.click(within(sheet).getByRole("checkbox", { name: "example.com" }));
    expect(await within(sheet).findByText("Token verified", {}, { timeout: 3000 })).toBeVisible();
    expect(checks.at(-1)).toMatchObject({ provider: "desec", apiToken: "right", zones: ["example.com"] });
    // The check of the picked zone names only it; the other zone the token
    // reached stays offered (M10 of the review).
    expect(within(sheet).getByRole("checkbox", { name: "example.org" })).not.toBeChecked();
    await user.click(within(sheet).getByRole("checkbox", { name: "example.org" }));
    await waitFor(() => expect(checks.at(-1)).toMatchObject({ zones: ["example.com", "example.org"] }));
    await user.click(within(sheet).getByRole("checkbox", { name: "example.org" }));
    expect(await within(sheet).findByText("Token verified", {}, { timeout: 3000 })).toBeVisible();
    expect(within(sheet).getByText("Can add records")).toBeVisible();
    expect(within(sheet).getByText("Adding A and AAAA unconfirmed")).toBeVisible();
    expect(sheet).toHaveTextContent("deSEC keeps example.com's records for at least 3600 s");
    await expectAccessible(container);
    await user.click(review);
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]?.spec?.kind.value).toMatchObject({
      provider: "desec",
      zones: ["example.com"],
      apiToken: "right",
      strictZones: [],
    });
  });

  it("takes deSEC domains by name when the token can't list them, and warns of a token-managing token", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: { listDnsProviders: () => ({ providers: [] }), checkDnsProvider: rest(checks, { listed: false }) },
    });
    const card = await screen.findByRole("article", { name: "More DNS providers" });
    await user.click(within(card).getByRole("button", { name: "Connect deSEC" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect deSEC" });
    await user.type(within(sheet).getByLabelText("API token"), "manager");
    expect(await within(sheet).findByText("Token works · enter its domains", {}, { timeout: 5000 })).toBeVisible();
    expect(sheet).toHaveTextContent("deSEC doesn't list this token's domains.");
    await user.type(within(sheet).getByLabelText("Zones"), "example.net");
    expect(await within(sheet).findByText("Token verified", {}, { timeout: 3000 })).toBeVisible();
    expect(checks.at(-1)).toMatchObject({ zones: ["example.net"] });
    expect(within(sheet).getByLabelText("Zones")).toBeVisible();
    expect(sheet).toHaveTextContent("Use a deSEC token without perm_manage_tokens.");
  });

  it("refuses a DigitalOcean token that can't delete records", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: {
        listDnsProviders: () => ({ providers: [] }),
        checkDnsProvider: rest(checks, { deleteRight: LACKS }),
      },
    });
    const card = await screen.findByRole("article", { name: "More DNS providers" });
    await user.click(within(card).getByRole("button", { name: "Connect DigitalOcean" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect DigitalOcean" });
    expect(sheet).toHaveTextContent("A custom token with domain read and update.");
    await user.type(within(sheet).getByLabelText("API token"), "right");
    await user.click(await within(sheet).findByRole("checkbox", { name: "example.org" }, { timeout: 5000 }));
    expect(await within(sheet).findByText("Can't delete records", {}, { timeout: 3000 })).toBeVisible();
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();
    expect(sheet).not.toHaveTextContent("keeps example.org's records for at least");
  });

  it("asks for the token again to change a saved deSEC connection's zones", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    const saved = create(DnsProviderInfoSchema, {
      id: "dnp_d",
      name: "desec",
      provider: "desec",
      zones: ["example.com"],
      everyProject: true,
      revision: 3n,
      makesTokensReason: "perm_manage_tokens",
    });
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: { listDnsProviders: () => ({ providers: [saved] }), checkDnsProvider: rest(checks) },
    });
    const card = await screen.findByRole("article", { name: "deSEC" });
    expect(
      within(await screen.findByRole("article", { name: "More DNS providers" })).queryByRole("button", {
        name: "Connect deSEC",
      }),
    ).toBeNull();
    expect(card).toHaveTextContent("This token can make other tokens. Make one without that right.");
    await user.click(within(card).getByRole("button", { name: "Manage" }));
    const sheet = await screen.findByRole("dialog", { name: "DNS provider desec" });
    const zones = within(sheet).getByLabelText("Zones");
    await user.clear(zones);
    await user.type(zones, "example.com, example.org");
    expect(await within(sheet).findByText("Enter the token again to change the zones.")).toBeVisible();
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();
  });
});

describe("Traffic path at a guarded REST provider", () => {
  it("says the TTL floor and until when a spent budget holds the records up", async () => {
    const until = new Date(Date.UTC(2026, 11, 20, 3, 10));
    const entry = create(TrafficEntrySchema, {
      provider: "desec",
      providerKind: "desec",
      zone: "example.com",
      ttl: 3600,
      ttlFloor: 3600,
      budgetUntil: timestampFromDate(until),
    });
    renderWithApi(<GuardedIssues entry={entry} domain="example.com" refresh={() => {}} canCheck />, {});
    expect(await screen.findByText("deSEC's request budget for this account is spent")).toBeVisible();
    expect(screen.getByText(/Dockwell checks example.com's records again at/)).toBeVisible();
    expect(screen.getByText("deSEC keeps example.com's records for at least 3600 s")).toBeVisible();
    expect(
      screen.getByText(
        "A server that fails can stay in some visitors' DNS for up to an hour; ask deSEC to lower the minimum TTL.",
      ),
    ).toBeVisible();
  });
});

describe("Route 53", () => {
  it("scopes every change to the picked ARNs and types, with listing opt-in", () => {
    const ids = ["ZONE1", "ZONE2"];
    const Resource = ids.map((id) => `arn:aws:route53:::hostedzone/${id}`);
    const scoped = [
      { Effect: "Allow", Action: ["route53:GetHostedZone", "route53:ListResourceRecordSets"], Resource },
      {
        Effect: "Allow",
        Action: "route53:ChangeResourceRecordSets",
        Resource,
        Condition: {
          "ForAllValues:StringEquals": { "route53:ChangeResourceRecordSetsRecordTypes": ["A", "AAAA", "TXT"] },
        },
      },
    ];
    expect(JSON.parse(route53Policy(ids, false)).Statement).toEqual(scoped);
    expect(JSON.parse(route53Policy(ids, true)).Statement).toEqual([
      ...scoped,
      { Effect: "Allow", Action: "route53:ListHostedZones", Resource: "*" },
    ]);
    expect(route53Policy(["Z*"], true)).toBe("");
  });
  it("picks a public zone by ID and plans its resolved name without a token", async () => {
    const user = userEvent.setup();
    const proposed = planned();
    const checks: CheckDnsProviderRequest[] = [];
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: {
        listDnsProviders: () => ({ providers: [] }),
        checkDnsProvider: (req: CheckDnsProviderRequest) => {
          checks.push(req);
          if (!req.route53?.hostedZoneIds.length)
            return {
              state: DnsProviderState.REACHES,
              reaches: ["example.org", "other.org"],
              zones: [
                { zone: "example.org", detail: "ZONE1" },
                { zone: "other.org", detail: "ZONE2" },
              ],
            };
          return {
            state: DnsProviderState.REACHES,
            reaches: ["example.org"],
            zones: [{ zone: "example.org", detail: "ZONE1" }],
            scope: [{ zone: "example.org", type: "TXT", operation: "add", nameScope: "random", state: HAS }],
          };
        },
      },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    await user.click(await screen.findByRole("button", { name: "Connect Route 53" }));
    const sheet = within(await screen.findByRole("dialog", { name: "Connect Route 53" }));
    await user.type(sheet.getByLabelText("Access key ID"), "USER");
    await user.type(sheet.getByLabelText("Secret access key"), "fake");
    await user.click(await sheet.findByRole("checkbox", { name: /example.org/ }, { timeout: 5000 }));
    await sheet.findByText("Access key verified", {}, { timeout: 5000 });
    expect(checks.at(-1)).toMatchObject({
      apiToken: "",
      route53: { accessKeyId: "USER", secretAccessKey: "fake", hostedZoneIds: ["ZONE1"] },
    });
    await user.click(sheet.getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]?.spec?.kind.value).toMatchObject({
      zones: ["example.org"],
      provider: "route53",
      apiToken: "",
      route53: { hostedZoneIds: ["ZONE1"] },
    });
  });
});
