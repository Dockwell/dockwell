// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { type PlanCloudProjectRequest, Role, UserSchema, type WatchServersResponse } from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { authState, mira } from "../../test/auth";
import { feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { DIGITALOCEAN_SCOPES } from "../settings/DigitalOceanCard";

const summary = (needsReview: number) => ({
  providers: [
    { provider: "hetzner", connected: false },
    { provider: "digitalocean", connected: true, servers: 1, needsReview },
  ],
});

const review = {
  servers: [
    {
      provider: "digitalocean",
      name: "web-5",
      providerId: "502",
      cleanupNeeded: true,
      hourly: "USD 0.02679",
      monthly: "USD 18",
    },
  ],
  unresolved: [
    {
      provider: "digitalocean",
      receipt: "csv_lost",
      name: "web-4",
      attemptedAt: timestampFromDate(new Date(2026, 11, 20, 8, 0)),
      candidates: [
        { id: "501", ipv4: "198.51.100.21", createdAt: timestampFromDate(new Date(2026, 11, 20, 8, 1)) },
        { id: "777", ipv4: "203.0.113.50" },
      ],
      joinAttempts: ["198.51.100.21"],
    },
  ],
};

function servers(listCloudReview = vi.fn(() => review)) {
  const watch = feed<WatchServersResponse>();
  watch.push(changed(aServer({ id: "srv_1", name: "hz-1" })), snapshotComplete);
  return {
    watchServers: watch.stream,
    listCloudAccounts: () => summary(2),
    listCloudReview,
    listHetznerOptions: () => ({ connected: false }),
  };
}

describe("cloud servers that need review (ADR 0146)", () => {
  it("shows an admin each lost create and each server left behind, with what it costs and a way to review it", async () => {
    const user = userEvent.setup();
    renderAt("/servers", { servers: servers() });
    await screen.findByText("DigitalOcean didn't say whether it created web-4");
    expect(screen.getByText("web-5 is still at DigitalOcean")).toBeInTheDocument();
    expect(screen.getByText("Billed by DigitalOcean while it exists: USD 0.02679 an hour.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Review deletion" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Review" }));
    const sheet = await screen.findByRole("dialog", { name: "Resolve web-4's create" });
    const boxes = within(sheet).getAllByRole("checkbox");
    expect(boxes).toHaveLength(2);
    expect(boxes.every((box) => !(box as HTMLInputElement).checked)).toBe(true);
    expect(within(sheet).getByText(/ID 501/)).toBeInTheDocument();
    expect(within(sheet).getByText(/ID 777 · 203\.0\.113\.50/)).toBeInTheDocument();
    expect(within(sheet).getByText("Tried to join from 198.51.100.21")).toBeInTheDocument();
    expect(within(sheet).getByRole("button", { name: "Review closing it" })).toBeInTheDocument();
    await user.click(boxes[0] as HTMLElement);
    expect(within(sheet).getByRole("button", { name: "Review deletion" })).toBeInTheDocument();
  });

  it("keeps unknown, retired and unassigned reserved IPs distinct", async () => {
    const user = userEvent.setup();
    const domain = "shop.example.com";
    const u = { provider: "digitalocean", domain, name: domain };
    renderAt("/servers", {
      servers: {
        ...servers(),
        listCloudReview: () => ({
          entries: [{ provider: "digitalocean", name: domain }],
          unresolved: [
            {
              ...u,
              receipt: "fen_old/4",
              failure: "Retired at DigitalOcean. Check whether 203.0.113.9 is still billed.",
            },
            {
              ...u,
              receipt: "fen_lost",
              candidates: [{ id: "203.0.113.10" }, { id: "203.0.113.11", holder: "web-1" }],
            },
            {
              ...u,
              receipt: "fen_offline",
              domain: "offline.example.com",
              failure: "Unavailable",
              candidates: [{ id: "203.0.113.12" }],
            },
          ],
        }),
      },
    });
    await screen.findByText("203.0.113.9 may still be billed at DigitalOcean.");
    expect(screen.getByText("DigitalOcean couldn't be read. Check the account before reviewing.")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Review" }));
    const sheet = await screen.findByRole("dialog");
    expect(within(sheet).getByText("203.0.113.10 · Unassigned")).toBeInTheDocument();
    expect(within(sheet).getByText("203.0.113.11 on web-1")).toBeInTheDocument();
    expect(within(sheet).queryByText(/203\.0\.113\.12/)).not.toBeInTheDocument();
  });

  it("gives someone below an admin a count, and never reads what an admin reviews", async () => {
    const listCloudReview = vi.fn(() => review);
    renderAt("/servers", {
      auth: { getAuthState: () => authState({ user: create(UserSchema, { ...mira, role: Role.VIEWER }) }) },
      servers: servers(listCloudReview),
    });
    await screen.findByText("Needs an admin's review");
    expect(screen.getByText("2 at DigitalOcean")).toBeInTheDocument();
    expect(screen.queryByText(/web-4/)).not.toBeInTheDocument();
    expect(listCloudReview).not.toHaveBeenCalled();
  });
});

describe("billed servers stay in view until DigitalOcean confirms them gone (ADR 0146)", () => {
  const keptOnly = {
    providers: [{ provider: "digitalocean", connected: true, servers: 1, kept: 1, needsReview: 0 }],
  };
  const keptReview = {
    servers: [
      {
        provider: "digitalocean",
        name: "web-3",
        providerId: "503",
        serverId: "srv_gone",
        kept: true,
        hourly: "USD 0.02679",
      },
    ],
    unresolved: [
      {
        provider: "digitalocean",
        receipt: "csv_deleting",
        name: "web-7",
        deleting: ["504"],
        failure: "DigitalOcean didn't confirm deleting 504, so it may still be billed.",
      },
    ],
  };
  const watch = () => {
    const w = feed<WatchServersResponse>();
    w.push(changed(aServer({ id: "srv_1", name: "hz-1" })), snapshotComplete);
    return w.stream;
  };

  it("shows an admin a server kept at DigitalOcean with what it costs, and a deletion it hasn't confirmed, when nothing needs review", async () => {
    renderAt("/servers", {
      servers: {
        watchServers: watch(),
        listCloudAccounts: () => keptOnly,
        listCloudReview: () => keptReview,
        listHetznerOptions: () => ({ connected: false }),
      },
    });
    await screen.findByText("web-3 is kept at DigitalOcean");
    expect(screen.getByText("Billed by DigitalOcean while it exists: USD 0.02679 an hour.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Delete at DigitalOcean" })).toBeInTheDocument();
    expect(screen.getByText("DigitalOcean hasn't confirmed deleting web-7's servers")).toBeInTheDocument();
    expect(
      screen.getByText("DigitalOcean didn't confirm deleting 504, so it may still be billed."),
    ).toBeInTheDocument();
  });

  it("tells someone below an admin how many servers are kept and billed there", async () => {
    renderAt("/servers", {
      auth: { getAuthState: () => authState({ user: create(UserSchema, { ...mira, role: Role.VIEWER }) }) },
      servers: { watchServers: watch(), listCloudAccounts: () => keptOnly },
    });
    await screen.findByText("Kept outside the fleet");
    expect(screen.getByText("1 at DigitalOcean, billed there")).toBeInTheDocument();
  });
});

describe("DigitalOcean on Integrations (ADR 0146)", () => {
  it("asks for a custom-scoped token, lists the 16 scopes to copy, and links to make one", async () => {
    const user = userEvent.setup();
    renderAt("/settings/integrations", {
      servers: { listCloudAccounts: () => ({ providers: [{ provider: "digitalocean", connected: false }] }) },
    });
    const card = await screen.findByRole("article", { name: "DigitalOcean Droplets" });
    await within(card).findByText("Not connected");
    await user.click(within(card).getByRole("button", { name: "Connect" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect DigitalOcean" });
    expect(within(sheet).getByText("Use a custom-scoped token")).toBeInTheDocument();
    for (const scope of DIGITALOCEAN_SCOPES) expect(within(sheet).getByText(scope)).toBeInTheDocument();
    expect(within(sheet).getAllByRole("listitem")).toHaveLength(16);
    expect(within(sheet).getByRole("button", { name: "Copy scopes" })).toBeInTheDocument();
    expect(within(sheet).getByRole("link", { name: "Make a token" })).toHaveAttribute(
      "href",
      "https://cloud.digitalocean.com/account/api/tokens/new",
    );
    expect(within(sheet).getByRole("button", { name: "Review connection" })).toBeDisabled();
    await user.type(within(sheet).getByLabelText("API token"), "dop_v1_synthetic");
    expect(within(sheet).getByRole("button", { name: "Review connection" })).toBeEnabled();
  });
});

describe("Vultr on Integrations (ADR 0146)", () => {
  it("lists the addresses its access control must allow, to copy, and says a personal key reaches the whole account", async () => {
    const user = userEvent.setup();
    renderAt("/settings/integrations", {
      servers: {
        listCloudAccounts: () => ({
          providers: [{ provider: "vultr", connected: false, allowFrom: ["203.0.113.1", "2001:db8::1"] }],
        }),
      },
    });
    const card = await screen.findByRole("article", { name: "Vultr" });
    await within(card).findByText("Not connected");
    await user.click(within(card).getByRole("button", { name: "Connect" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect Vultr" });
    expect(
      within(sheet).getByText(
        "This key reaches the whole Vultr account. Use a user with a policy for compute instances, and allow only these addresses.",
      ),
    ).toBeInTheDocument();
    expect(within(sheet).getByText("203.0.113.1")).toBeInTheDocument();
    expect(within(sheet).getByText("2001:db8::1")).toBeInTheDocument();
    expect(within(sheet).getByRole("button", { name: "Copy addresses" })).toBeInTheDocument();
    expect(within(sheet).getByRole("button", { name: "Review connection" })).toBeDisabled();
    await user.type(within(sheet).getByLabelText("API key"), "synthetic");
    expect(within(sheet).getByRole("button", { name: "Review connection" })).toBeEnabled();
  });
});

describe("a revoked key's open receipts can be retired (ADR 0146)", () => {
  for (const [provider, name, button, label] of [
    ["digitalocean", "DigitalOcean Droplets", "Replace token", "API token"],
    ["vultr", "Vultr", "Replace key", "API key"],
  ] as const) {
    it(`lets an admin at ${provider} plan retiring what the old key can't check, with no new key`, async () => {
      const user = userEvent.setup();
      const planCloudProject = vi.fn((_req: PlanCloudProjectRequest) => ({}));
      renderAt("/settings/integrations", {
        servers: {
          listCloudAccounts: () => ({ providers: [{ provider, connected: true, servers: 1, needsReview: 1 }] }),
        },
        changes: { planCloudProject },
      });
      const card = await screen.findByRole("article", { name });
      await within(card).findByText("Connected");
      await user.click(within(card).getByRole("button", { name: button }));
      const sheet = await screen.findByRole("dialog");
      const review = within(sheet).getByRole("button", { name: "Review connection" });
      expect(review).toBeDisabled();
      expect(within(sheet).getByLabelText(label)).toBeInTheDocument();
      await user.click(within(sheet).getByRole("checkbox", { name: /Retire what Dockwell can't check/ }));
      expect(within(sheet).getByText(/Servers may still exist and be billed at/)).toBeInTheDocument();
      expect(review).toBeEnabled();
      await user.click(review);
      await waitFor(() => expect(planCloudProject).toHaveBeenCalledTimes(1));
      expect(planCloudProject.mock.calls[0]?.[0]).toMatchObject({ provider, apiToken: "", retireOpen: true });
    });
  }

  it("offers no retirement when nothing is open", async () => {
    const user = userEvent.setup();
    renderAt("/settings/integrations", {
      servers: {
        listCloudAccounts: () => ({ providers: [{ provider: "vultr", connected: true, servers: 1, needsReview: 0 }] }),
      },
    });
    const card = await screen.findByRole("article", { name: "Vultr" });
    await within(card).findByText("Connected");
    await user.click(within(card).getByRole("button", { name: "Replace key" }));
    const sheet = await screen.findByRole("dialog");
    expect(within(sheet).queryByRole("checkbox")).toBeNull();
  });

  it("keeps a retired server on Servers when its provider is disconnected and nothing needs review, with where to check it", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(changed(aServer({ id: "srv_1", name: "hz-1" })), snapshotComplete);
    renderAt("/servers", {
      servers: {
        watchServers: watch.stream,
        listCloudAccounts: () => ({ providers: [{ provider: "vultr", connected: false, needsReview: 0, retired: 1 }] }),
        listCloudReview: () => ({
          servers: [{ provider: "vultr", name: "web-8", providerId: "inst-8", retired: true }],
        }),
        listHetznerOptions: () => ({ connected: false }),
      },
    });
    await screen.findByText("web-8 was retired at Vultr");
    expect(
      screen.getByText("It may still exist at Vultr and be billed. Delete it there if you don't want it."),
    ).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Check at Vultr" })).toHaveAttribute("href", "https://my.vultr.com/");
  });

  it("tells someone below an admin how many retired servers may still be billed, disconnected or not", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(changed(aServer({ id: "srv_1", name: "hz-1" })), snapshotComplete);
    renderAt("/servers", {
      auth: { getAuthState: () => authState({ user: create(UserSchema, { ...mira, role: Role.VIEWER }) }) },
      servers: {
        watchServers: watch.stream,
        listCloudAccounts: () => ({ providers: [{ provider: "digitalocean", connected: false, retired: 2 }] }),
      },
    });
    await screen.findByText("Retired, may still be billed");
    expect(screen.getByText("2 at DigitalOcean")).toBeInTheDocument();
  });

  it("shows a retired server apart, as maybe still billed, with no way to delete it from here", async () => {
    renderAt("/servers", {
      servers: {
        watchServers: (() => {
          const w = feed<WatchServersResponse>();
          w.push(changed(aServer({ id: "srv_1", name: "hz-1" })), snapshotComplete);
          return w.stream;
        })(),
        listCloudAccounts: () => ({
          providers: [{ provider: "vultr", connected: true, servers: 1, needsReview: 1 }],
        }),
        listCloudReview: () => ({
          servers: [{ provider: "vultr", name: "web-8", providerId: "inst-8", retired: true, cleanupNeeded: true }],
        }),
        listHetznerOptions: () => ({ connected: false }),
      },
    });
    await screen.findByText("web-8 was retired at Vultr");
    expect(
      screen.getByText("It may still exist at Vultr and be billed. Delete it there if you don't want it."),
    ).toBeInTheDocument();
    expect(screen.queryByText("web-8 is still at Vultr")).toBeNull();
    expect(screen.queryByRole("button", { name: "Review deletion" })).toBeNull();
  });
});

describe("Vultr's key permissions (ADR 0146)", () => {
  it("says creating, deleting and tagging servers aren't checked, as Vultr has no scopes to read", async () => {
    const user = userEvent.setup();
    renderAt("/settings/integrations", {
      servers: { listCloudAccounts: () => ({ providers: [{ provider: "vultr", connected: false }] }) },
    });
    const card = await screen.findByRole("article", { name: "Vultr" });
    await within(card).findByText("Not connected");
    await user.click(within(card).getByRole("button", { name: "Connect" }));
    const sheet = await screen.findByRole("dialog", { name: "Connect Vultr" });
    const list = within(sheet).getByRole("list", { name: "What the key may do" });
    const rows = within(list).getAllByRole("listitem");
    expect(rows.map((row) => row.textContent)).toEqual([
      "Create serversNot checked",
      "Delete serversNot checked",
      "Tag serversNot checked",
    ]);
  });
});

describe("a cloud server's header (ADR 0146)", () => {
  it("names the provider that made it", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(
        aServer({ id: "srv_v", name: "web-9", cloud: { provider: "vultr", name: "web-9", providerId: "inst-9" } }),
      ),
      snapshotComplete,
    );
    renderAt("/servers/srv_v", { servers: { watchServers: watch.stream } });
    await screen.findByRole("heading", { level: 1, name: "web-9" });
    expect(
      screen.getByText((_, el) => el?.tagName === "SPAN" && el.textContent === "Vultr · web-9"),
    ).toBeInTheDocument();
    expect(screen.queryByText(/Hetzner Cloud/)).toBeNull();
  });
});
