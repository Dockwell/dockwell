// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { PlanAction, PlanSchema, ProviderAction, StepProgressSchema, StepState } from "@dockwell/api";
import { screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { renderWithApi } from "../../test/render";
import { PlanSteps } from "./PlanSteps";
import { CloudflareSteps } from "./ProviderSteps";

const plan = create(PlanSchema, {
  servers: [
    {
      serverId: "srv_1",
      serverName: "hz-1",
      steps: [
        {
          resourceId: "rte_1:cf:1",
          resource: { kind: "route", name: "wiki" },
          provider: {
            provider: "cloudflare",
            action: ProviderAction.CREATE_RECORD,
            target: "example.com",
            name: "wiki.example.com",
            to: "CNAME to web-1's tunnel, proxied",
          },
        },
        {
          resourceId: "rte_1:cf:2",
          resource: { kind: "route", name: "wiki" },
          provider: {
            provider: "cloudflare",
            action: ProviderAction.ADD_RULE,
            target: "web-1",
            name: "*.example.com",
            to: "http://127.0.0.1:80",
            routing: "Every other name in web-1, the panel's among them, goes where it went",
          },
        },
        { resourceId: "rte_1", resource: { kind: "route", name: "wiki" } },
      ],
    },
  ],
});

describe("steps at Cloudflare", () => {
  it("lists what a plan writes at Cloudflare, in the order it runs, with what it writes and what else it moves", () => {
    renderWithApi(<CloudflareSteps plan={plan} />, {});
    const section = screen.getByRole("region", { name: "At Cloudflare" });
    const rows = within(section).getAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("Write the DNS record for wiki.example.com at Cloudflare");
    expect(rows[0]).toHaveTextContent("Writes CNAME to web-1's tunnel, proxied");
    expect(rows[1]).toHaveTextContent("Add *.example.com to the tunnel web-1 at Cloudflare");
    expect(rows[1]).toHaveTextContent("Every other name in web-1, the panel's among them, goes where it went");
  });

  // R4: a fleet route that goes down to one server has its provider steps on each
  // server's plan. Each departure note is said once.
  it("says each step once when it is on more than one server's plan", () => {
    const stays = (provider: string) => ({
      resourceId: "rte_1",
      resource: { kind: "route", name: "app" },
      action: PlanAction.NONE,
      provider: {
        provider,
        providerKind: provider,
        action: ProviderAction.DNS_ADDRESS_STAYS,
        target: "zone-1",
        name: "app.example.com",
        was: "A 198.51.100.20",
        routing: `A 198.51.100.20 may still be published for app.example.com at ${provider}`,
      },
    });
    const shrink = create(PlanSchema, {
      servers: [
        { serverId: "srv_1", serverName: "hz-1", steps: [stays("cloudflare"), stays("hetzner")] },
        { serverId: "srv_2", serverName: "hz-2", steps: [stays("cloudflare"), stays("hetzner")] },
      ],
    });
    renderWithApi(<CloudflareSteps plan={shrink} />, {});
    const rows = screen.getAllByText(/A 198\.51\.100\.20 may stay published for app\.example\.com at/);
    expect(rows.map((r) => r.textContent)).toEqual([
      "A 198.51.100.20 may stay published for app.example.com at cloudflare",
      "A 198.51.100.20 may stay published for app.example.com at hetzner",
    ]);
  });

  it("says nothing for a plan that writes nothing there", () => {
    const { container } = renderWithApi(<CloudflareSteps plan={create(PlanSchema, {})} />, {});
    expect(container).toBeEmptyDOMElement();
  });

  it("says what a step at Cloudflare did once it's done, in its own words rather than its route's", () => {
    renderWithApi(
      <PlanSteps
        plan={plan}
        progress={[create(StepProgressSchema, { serverId: "srv_1", resourceId: "rte_1:cf:1", state: StepState.DONE })]}
      />,
      {},
    );
    expect(screen.getByText("Wrote the DNS record for wiki.example.com at Cloudflare")).toBeVisible();
  });

  it("says a step that writes nothing leaves what's there as it is, not that it removes it", () => {
    const letGo = create(PlanSchema, {
      servers: [
        {
          serverId: "srv_1",
          serverName: "hz-1",
          steps: [
            {
              resourceId: "rte_1:cf:1",
              resource: { kind: "route", name: "wiki" },
              action: PlanAction.NONE,
              provider: {
                provider: "cloudflare",
                action: ProviderAction.DELETE_RECORD,
                target: "example.com",
                name: "wiki.example.com",
                routing: "Dockwell lets go of it, and it stays as it is",
              },
            },
            {
              resourceId: "rte_1:cf:2",
              resource: { kind: "route", name: "wiki" },
              action: PlanAction.DELETE,
              provider: {
                provider: "cloudflare",
                action: ProviderAction.DELETE_RECORD,
                target: "example.com",
                name: "old.example.com",
              },
            },
          ],
        },
      ],
    });
    renderWithApi(<CloudflareSteps plan={letGo} />, {});
    const rows = within(screen.getByRole("region", { name: "At Cloudflare" })).getAllByRole("listitem");
    expect(rows[0]).toHaveTextContent("Leave the DNS record for wiki.example.com as it is at Cloudflare");
    expect(rows[1]).toHaveTextContent("Remove the DNS record for old.example.com at Cloudflare");
  });

  // M5: Provider heading and copy follow explicit providerKind, never provider name prefixes.
  it("uses explicit providerKind instead of provider name prefix (M5)", () => {
    const customHetzner = create(PlanSchema, {
      servers: [
        {
          serverId: "srv_1",
          serverName: "hz-1",
          steps: [
            {
              resourceId: "rte_1:hz:1",
              resource: { kind: "route", name: "app" },
              action: PlanAction.CREATE,
              provider: {
                provider: "team-dns",
                providerKind: "hetzner",
                action: ProviderAction.CREATE_RECORD,
                target: "example.com",
                name: "app.example.com",
                to: "A 203.0.113.10",
              },
            },
          ],
        },
      ],
    });
    const { unmount } = renderWithApi(<CloudflareSteps plan={customHetzner} />, {});
    const hzSection = screen.getByRole("region", { name: "At Hetzner DNS" });
    expect(hzSection).toHaveTextContent("Write the DNS record for app.example.com at Hetzner");
    expect(hzSection).toHaveTextContent("Writes A 203.0.113.10");
    unmount();

    const cfPrefixedHetzner = create(PlanSchema, {
      servers: [
        {
          serverId: "srv_1",
          serverName: "hz-1",
          steps: [
            {
              resourceId: "rte_1:cf:1",
              resource: { kind: "route", name: "app" },
              action: PlanAction.CREATE,
              provider: {
                provider: "hetzner-cf",
                providerKind: "cloudflare",
                action: ProviderAction.CREATE_RECORD,
                target: "example.com",
                name: "app.example.com",
                to: "A 203.0.113.10",
              },
            },
          ],
        },
      ],
    });
    renderWithApi(<CloudflareSteps plan={cfPrefixedHetzner} />, {});
    const cfSection = screen.getByRole("region", { name: "At Cloudflare" });
    expect(cfSection).toHaveTextContent("Write the DNS record for app.example.com at Cloudflare");
  });
});

describe("steps at DigitalOcean (ADR 0146)", () => {
  it("heads DigitalOcean's steps as DigitalOcean's, and says a resolution resolves rather than deletes", () => {
    const resolution = create(PlanSchema, {
      servers: [
        {
          serverId: "srv_control",
          serverName: "control",
          steps: [
            {
              action: PlanAction.DELETE,
              resourceId: "csv_lost",
              resource: { kind: "cloud.server", name: "web-4" },
              provider: {
                provider: "digitalocean",
                providerKind: "digitalocean",
                action: ProviderAction.RESOLVE_CREATE,
                name: "web-4",
                to: "Close the create and keep the servers with its tag at DigitalOcean",
              },
            },
          ],
        },
      ],
    });
    renderWithApi(<CloudflareSteps plan={resolution} />, {});
    const section = screen.getByRole("region", { name: "At DigitalOcean" });
    expect(section).toHaveTextContent("Resolve web-4's lost create at DigitalOcean");
    expect(section).not.toHaveTextContent(/Delete web-4|Hetzner|Cloudflare/);
  });
});
