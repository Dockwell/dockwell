// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import {
  Capability,
  CapabilityState,
  ChangeSchema,
  ChangeState,
  type CheckDnsProviderRequest,
  DnsProviderInfoSchema,
  DnsProviderState,
  type ProposeChangeRequest,
  type WatchChangeResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { expectAccessible } from "../../test/a11y";
import { resource } from "../../test/apps";
import { feed, renderAt } from "../../test/render";
import { freeProviderName } from "./dns";

const saved = create(DnsProviderInfoSchema, {
  id: "dnp_1",
  name: "cloudflare",
  provider: "cloudflare",
  zones: ["example.com"],
  projects: ["prj_1"],
  strictZones: ["example.com"],
  revision: 7n,
});

afterEach(async () => {
  await activateLocale("en");
});

function planned() {
  return vi.fn((req: ProposeChangeRequest) => {
    void req;
    return {
      change: create(ChangeSchema, { id: "chg_dns", state: ChangeState.PLANNED, plan: { fingerprint: "abc" } }),
    };
  });
}

/** Cloudflare as the control plane checks it: right-token reaches two zones and writes in both. */
function cloudflare(checks: CheckDnsProviderRequest[]) {
  return (req: CheckDnsProviderRequest) => {
    checks.push(req);
    if (req.apiToken !== "right-token" && req.name === "") {
      return { state: DnsProviderState.REFUSED, detail: "Cloudflare: Invalid API Token (1000)" };
    }
    const reaches = ["example.com", "example.org"];
    if (req.zones.length === 0) return { state: DnsProviderState.REACHES, reaches };
    return {
      state: DnsProviderState.WRITES,
      reaches,
      zones: req.zones.map((zone) => ({ zone, writes: true })),
    };
  };
}

describe("DNS providers", () => {
  it("checks a token as it's pasted, picks every zone it reaches, and plans it once it writes", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    const proposed = planned();
    const { container } = renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: { listDnsProviders: () => ({ providers: [] }), checkDnsProvider: cloudflare(checks) },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    const card = await screen.findByRole("article", { name: "Cloudflare" });
    expect(card).toHaveTextContent("Not connected");
    expect(within(card).getByRole("link", { name: "How to route behind it" })).toBeVisible();
    await user.click(within(card).getByRole("button", { name: "Connect" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect Cloudflare" });
    const review = within(sheet).getByRole("button", { name: "Review plan" });
    expect(review).toBeDisabled();
    expect(sheet).toHaveTextContent("An API token with Zone:Read and DNS:Edit for your zones.");

    await user.type(within(sheet).getByLabelText("API token"), "wrong");
    expect(await within(sheet).findByText("Wrong token", {}, { timeout: 3000 })).toBeVisible();
    expect(sheet).toHaveTextContent("Cloudflare: Invalid API Token (1000)");
    expect(review).toBeDisabled();

    await user.clear(within(sheet).getByLabelText("API token"));
    await user.type(within(sheet).getByLabelText("API token"), "right-token");
    // Of several zones, none is picked, as a check writes in each one picked, and the
    // token reaching more than it's used for says so at once.
    expect(await within(sheet).findByText("Token works · pick its zones", {}, { timeout: 5000 })).toBeVisible();
    expect(within(sheet).getByRole("checkbox", { name: "example.com" })).not.toBeChecked();
    expect(within(sheet).getByRole("checkbox", { name: "example.org" })).not.toBeChecked();
    expect(within(sheet).getByRole("link", { name: "Scope it to these zones" })).toBeVisible();
    expect(review).toBeDisabled();
    expect(checks.filter((c) => c.zones.length > 0)).toHaveLength(0);
    await expectAccessible(container);

    await user.click(within(sheet).getByRole("checkbox", { name: "example.com" }));
    expect(await within(sheet).findByText("Can write DNS for example.com", {}, { timeout: 3000 })).toBeVisible();
    expect(checks.at(-1)).toMatchObject({ apiToken: "right-token", zones: ["example.com"] });
    expect(within(sheet).getByRole("link", { name: "Scope it to these zones" })).toBeVisible();

    await user.click(review);
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    const edit = proposed.mock.calls[0]?.[0].edits[0];
    expect(edit?.resource).toMatchObject({ kind: "dns.provider", name: "cloudflare" });
    expect(edit?.spec?.kind.value).toMatchObject({
      provider: "cloudflare",
      zones: ["example.com"],
      apiToken: "right-token",
      everyProject: true,
      projects: [],
    });
  });

  it("picks the one zone a token reaches, and says nothing of scope", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: {
        listDnsProviders: () => ({ providers: [] }),
        checkDnsProvider: (req) => {
          checks.push(req);
          if (req.zones.length === 0) return { state: DnsProviderState.REACHES, reaches: ["example.com"] };
          return {
            state: DnsProviderState.WRITES,
            reaches: ["example.com"],
            zones: [{ zone: "example.com", writes: true }],
          };
        },
      },
    });
    const card = await screen.findByRole("article", { name: "Cloudflare" });
    await user.click(within(card).getByRole("button", { name: "Connect" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect Cloudflare" });
    await user.type(within(sheet).getByLabelText("API token"), "one-zone-token");
    expect(await within(sheet).findByText("Can write DNS for example.com", {}, { timeout: 5000 })).toBeVisible();
    expect(within(sheet).getByRole("checkbox", { name: "example.com" })).toBeChecked();
    expect(within(sheet).queryByRole("link", { name: "Scope it to these zones" })).toBeNull();
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeEnabled();
  });

  it("changes a provider's zones without asking for its token again", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    const proposed = planned();
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: { listDnsProviders: () => ({ providers: [saved] }), checkDnsProvider: cloudflare(checks) },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    const card = await screen.findByRole("article", { name: "Cloudflare" });
    expect(within(card).getByText("Connected")).toBeVisible();
    expect(card).toHaveTextContent("cloudflare proves names by DNS");
    expect(card).toHaveTextContent("example.com");
    await user.click(within(card).getByRole("button", { name: "Manage" }));
    const sheet = await screen.findByRole("dialog", { name: "DNS provider cloudflare" });
    expect(within(sheet).getByLabelText("API token")).toHaveAttribute("placeholder", "Kept unless you paste one");
    expect(await within(sheet).findByText("Can write DNS for example.com", {}, { timeout: 3000 })).toBeVisible();
    // Nothing changed yet, so there's nothing to plan.
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();
    await user.click(await within(sheet).findByRole("checkbox", { name: "example.org" }));
    expect(await within(sheet).findByText("Can write DNS for 2 zones", {}, { timeout: 3000 })).toBeVisible();
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    const edit = proposed.mock.calls[0]?.[0].edits[0];
    expect(edit?.baseRevision).toBe(7n);
    expect(edit?.spec?.kind.value).toMatchObject({
      everyProject: false,
      zones: ["example.com", "example.org"],
      apiToken: "",
      // An edit is the whole spec, so the projects it serves, and the zones it set to
      // Full (strict), go back as they are.
      projects: ["prj_1"],
      strictZones: ["example.com"],
    });
    // The saved token was checked by name; none was sent.
    expect(checks.every((c) => c.name === "cloudflare" && c.apiToken === "")).toBe(true);
  });
  it("requires a named project before narrowing and sends the saved revision", async () => {
    const user = userEvent.setup();
    const proposed = planned();
    const every = create(DnsProviderInfoSchema, { ...saved, everyProject: true, projects: [] });
    renderAt("/settings/integrations", {
      resources: { listResources: () => ({ resources: [resource("prj_store", "project", "org_1", "store")] }) },
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: { listDnsProviders: () => ({ providers: [every] }), checkDnsProvider: cloudflare([]) },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    const card = await screen.findByRole("article", { name: "Cloudflare" });
    await user.click(within(card).getByRole("button", { name: "Manage" }));
    const sheet = await screen.findByRole("dialog", { name: "DNS provider cloudflare" });
    await user.click(within(sheet).getByRole("switch", { name: "Only some projects" }));
    expect(within(sheet).getByText("Pick a project, or serve every project.")).toBeVisible();
    const review = within(sheet).getByRole("button", { name: "Review plan" });
    expect(review).toBeDisabled();
    await user.click(await within(sheet).findByRole("checkbox", { name: "store" }));
    expect(review).toBeEnabled();
    await user.click(review);
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]).toMatchObject({
      baseRevision: 7n,
      spec: { kind: { value: { everyProject: false, projects: ["prj_store"] } } },
    });
  });

  it("offers to widen a provider that serves no project", async () => {
    const user = userEvent.setup();
    const proposed = planned();
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: { listDnsProviders: () => ({ providers: [{ ...saved, projects: [] }] }) },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    const card = await screen.findByRole("article", { name: "Cloudflare" });
    expect(card).toHaveTextContent("Serves no project");
    await user.click(within(card).getByRole("button", { name: "Use it for every project" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]).toMatchObject({
      baseRevision: 7n,
      spec: { kind: { value: { everyProject: true, projects: [] } } },
    });
  });
});

describe("records kept at Cloudflare", () => {
  it("lists what a provider keeps of records made by hand, and puts one back as its own plan", async () => {
    const user = userEvent.setup();
    const proposed = planned();
    const keeping = create(DnsProviderInfoSchema, {
      id: "dnp_1",
      name: "cloudflare",
      provider: "cloudflare",
      zones: ["example.com"],
      projects: ["prj_1"],
      strictZones: ["example.com"],
      kept: [
        { id: "pending:1", name: "vpn.example.com", record: "CNAME elsewhere.example.net", nameFree: true },
        { id: "pending:2", name: "mail.example.com", record: "A 203.0.113.9", nameFree: false },
      ],
    });
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      domains: { listDnsProviders: () => ({ providers: [keeping] }) },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    const card = await screen.findByRole("article", { name: "Cloudflare" });
    // A line until asked for, so the card stays as tall as its row (#786).
    expect(card).toHaveTextContent("2 records kept");
    await user.click(within(card).getByRole("button", { name: "Show" }));
    const kept = await within(card).findByRole("list", { name: "Records kept" });
    expect(kept).toHaveTextContent("Kept: vpn.example.com, CNAME elsewhere.example.net");
    expect(kept).toHaveTextContent("Kept: mail.example.com, A 203.0.113.9. Put back once its name is free");
    expect(within(kept).queryByRole("button", { name: "Put the record for mail.example.com back" })).toBeNull();
    await user.click(within(kept).getByRole("button", { name: "Put the record for vpn.example.com back" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]).toMatchObject({
      resource: { kind: "dns.provider", name: "cloudflare" },
      spec: {
        kind: {
          value: { zones: ["example.com"], projects: ["prj_1"], strictZones: ["example.com"], putBack: ["pending:1"] },
        },
      },
    });
  });
});

describe("Hetzner DNS", () => {
  it("connects Hetzner DNS from the Hetzner Cloud card, shows a fix for a read-only token, and plans once writable", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    const proposed = planned();
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      servers: { listHetznerOptions: () => ({ connected: false }) },
      domains: {
        listDnsProviders: () => ({ providers: [] }),
        checkDnsProvider: (req) => {
          checks.push(req);
          if (req.apiToken === "ro-token") {
            if (req.zones.length === 0) return { state: DnsProviderState.REACHES, reaches: ["example.com"] };
            return {
              state: DnsProviderState.CANT_WRITE,
              reaches: ["example.com"],
              zones: [
                {
                  zone: "example.com",
                  writes: false,
                  detail: "Hetzner refused DNS write. Create a Read & Write token in Hetzner Console",
                },
              ],
              capabilities: [
                {
                  capability: Capability.DNS,
                  state: CapabilityState.LACKS,
                  detail: "The Hetzner token lacks write access for DNS.",
                  fixUrl: "https://console.hetzner.cloud/",
                },
              ],
            };
          }
          if (req.zones.length === 0) return { state: DnsProviderState.REACHES, reaches: ["example.com"] };
          return {
            state: DnsProviderState.WRITES,
            reaches: ["example.com"],
            zones: [{ zone: "example.com", writes: true }],
          };
        },
      },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });

    const card = await screen.findByRole("article", { name: "Hetzner Cloud" });
    await user.click(within(card).getByRole("button", { name: "Connect DNS" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect Hetzner DNS" });
    const review = within(sheet).getByRole("button", { name: "Review plan" });

    // Read-only token is refused with a fix link to Hetzner Console.
    await user.type(within(sheet).getByLabelText("API token"), "ro-token");
    expect(await within(sheet).findByText("Can't write DNS", {}, { timeout: 5000 })).toBeVisible();
    expect(within(sheet).getByRole("link", { name: "Fix token rights at Hetzner" })).toHaveAttribute(
      "href",
      "https://console.hetzner.cloud/",
    );
    expect(review).toBeDisabled();

    // Replacing with a Read & Write token writes and enables Review plan.
    await user.clear(within(sheet).getByLabelText("API token"));
    await user.type(within(sheet).getByLabelText("API token"), "rw-token");
    expect(await within(sheet).findByText("Can write DNS for example.com", {}, { timeout: 5000 })).toBeVisible();
    await user.click(review);
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    const edit = proposed.mock.calls[0]?.[0].edits[0];
    expect(edit?.resource).toMatchObject({ kind: "dns.provider", name: "hetzner" });
    expect(edit?.spec?.kind.value).toMatchObject({
      provider: "hetzner",
      zones: ["example.com"],
      apiToken: "rw-token",
      useCloudProject: false,
      everyProject: true,
    });
  });

  it("reuses the connected Hetzner Cloud token for DNS without retyping it", async () => {
    const user = userEvent.setup();
    const checks: CheckDnsProviderRequest[] = [];
    const proposed = planned();
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [] }) },
      servers: { listHetznerOptions: () => ({ connected: true }) },
      domains: {
        listDnsProviders: () => ({ providers: [] }),
        checkDnsProvider: (req) => {
          checks.push(req);
          if (req.zones.length === 0) return { state: DnsProviderState.REACHES, reaches: ["example.com"] };
          return {
            state: DnsProviderState.WRITES,
            reaches: ["example.com"],
            zones: [{ zone: "example.com", writes: true }],
          };
        },
      },
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });

    const card = await screen.findByRole("article", { name: "Hetzner Cloud" });
    await user.click(await within(card).findByRole("button", { name: "Use for DNS" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect Hetzner DNS" });
    expect(within(sheet).getByRole("switch", { name: "Use connected Hetzner Cloud token" })).toBeChecked();
    expect(within(sheet).queryByLabelText("API token")).toBeNull();
    expect(await within(sheet).findByText("Can write DNS for example.com", {}, { timeout: 5000 })).toBeVisible();
    expect(checks.every((c) => c.provider === "hetzner" && c.useCloudProject && c.apiToken === "")).toBe(true);
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalled());
    expect(proposed.mock.calls[0]?.[0].edits[0]?.spec?.kind.value).toMatchObject({
      provider: "hetzner",
      zones: ["example.com"],
      apiToken: "",
      useCloudProject: true,
    });
  });
});

describe("dns", () => {
  it("names a new provider after Cloudflare, and never one that's taken", () => {
    expect(freeProviderName("cloudflare", [])).toBe("cloudflare");
    expect(freeProviderName("cloudflare", [saved])).toBe("cloudflare-2");
  });
});
