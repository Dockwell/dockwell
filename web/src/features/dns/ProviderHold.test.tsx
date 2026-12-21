// SPDX-License-Identifier: AGPL-3.0-only

import type { WatchServersResponse } from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const deleting = (provider: string, name: string, ids: string[]) => ({
  provider,
  receipt: `csv_${name}`,
  name,
  deleting: ids,
  failure: `Deleting ${ids.join(", ")} is paused after the restore, so it may still be billed. Stop the previous control plane, then resume provider work in Integrations.`,
});

const reviews = {
  digitalocean: { unresolved: [deleting("digitalocean", "web-4", ["501"])] },
  vultr: { unresolved: [deleting("vultr", "web-7", ["inst-1", "inst-2"])] },
};

const accounts = () => ({
  providers: [
    { provider: "digitalocean", connected: true, needsReview: 1 },
    { provider: "vultr", connected: true, needsReview: 1 },
  ],
});

describe("the restore hold on provider work (#1296)", () => {
  it("lists what waits by kind on Integrations, and resumes it all with one action", async () => {
    const user = userEvent.setup();
    let held = true;
    const resumeDnsWork = vi.fn(() => {
      held = false;
      return { unreadableZones: [] };
    });
    renderAt("/settings/integrations", {
      domains: {
        listDnsProviders: () => ({
          providers: [
            { id: "dnp_1", name: "deSEC", provider: "desec" },
            { id: "dnp_2", name: "Route 53", provider: "route53" },
          ],
          dnsWorkHeld: held,
        }),
        resumeDnsWork,
      },
      servers: {
        listCloudAccounts: accounts,
        listCloudReview: (req: { provider: string }) => reviews[req.provider as keyof typeof reviews],
      },
    });
    await screen.findByText("Provider work is paused after the restore");
    const waits = await screen.findByRole("list", { name: "What waits" });
    await within(waits).findByText("2 server deletions at Vultr");
    expect(
      within(waits)
        .getAllByRole("listitem")
        .map((row) => row.textContent),
    ).toEqual(["DNS changes at 2 providers", "1 server deletion at DigitalOcean", "2 server deletions at Vultr"]);
    expect(screen.queryByText(/Resume DNS work/)).toBeNull();
    await user.click(screen.getByRole("button", { name: "Resume provider work" }));
    await waitFor(() => expect(resumeDnsWork).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(screen.queryByText("Provider work is paused after the restore")).toBeNull());
  });

  it("says on Servers that a held deletion waits, with a link to the hold", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(changed(aServer({ id: "srv_1", name: "hz-1" })), snapshotComplete);
    renderAt("/servers", {
      domains: { listDnsProviders: () => ({ providers: [], dnsWorkHeld: true }) },
      servers: {
        watchServers: watch.stream,
        listCloudAccounts: accounts,
        listCloudReview: (req: { provider: string }) => reviews[req.provider as keyof typeof reviews],
        listHetznerOptions: () => ({ connected: false }),
      },
    });
    await screen.findByText("Deleting web-7's servers at Vultr is paused after the restore");
    expect(
      screen.getByText("Deleting web-4's servers at DigitalOcean is paused after the restore"),
    ).toBeInTheDocument();
    for (const link of screen.getAllByRole("link", { name: "Resume provider work" })) {
      expect(link).toHaveAttribute("href", "/settings/integrations#provider-hold");
    }
  });
});
