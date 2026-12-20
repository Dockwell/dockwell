// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Role, UserSchema, type WatchServersResponse } from "@dockwell/api";
import { screen, within } from "@testing-library/react";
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

describe("DigitalOcean on Integrations (ADR 0146)", () => {
  it("asks for a custom-scoped token, lists the 11 scopes to copy, and links to make one", async () => {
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
    expect(within(sheet).getAllByRole("listitem")).toHaveLength(11);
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
