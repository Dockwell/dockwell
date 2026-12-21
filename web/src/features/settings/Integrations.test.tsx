// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  BackupDestinationInfoSchema,
  ChangeSchema,
  ChangeState,
  ConnectionInfoSchema,
  ConnectionReach,
  LinkKind,
  type ProposeChangeRequest,
  Role,
  type UseDestinationAsConnectionRequest,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { expectAccessible } from "../../test/a11y";
import { authState, mira } from "../../test/auth";
import { feed, onPhone, renderAt } from "../../test/render";

import { aServer, changed, snapshotComplete } from "../../test/servers";

const MiB = 1024 * 1024;

const r2 = create(BackupDestinationInfoSchema, {
  id: "bds_1",
  name: "r2",
  endpoint: "https://example.r2.cloudflarestorage.com",
  bucket: "acme-backups",
  backups: 12,
  usedBytes: BigInt(186 * MiB),
  lastUpload: timestampFromDate(new Date(Date.now() - 40 * 60_000)),
});
// It took backups, then stopped: its newest didn't get there.
const refused = create(BackupDestinationInfoSchema, {
  id: "bds_3",
  name: "b2",
  endpoint: "https://s3.us-west-004.backblazeb2.com",
  bucket: "acme-offsite",
  backups: 3,
  usedBytes: BigInt(40 * MiB),
  lastUpload: timestampFromDate(new Date(Date.now() - 2 * 3_600_000)),
  lastFailure: timestampFromDate(new Date(Date.now() - 5 * 60_000)),
  lastFailureError: "the bucket refused it: AccessDenied. Check the destination's access key and secret",
});
const fresh = create(BackupDestinationInfoSchema, {
  id: "bds_2",
  name: "minio",
  endpoint: "https://minio.example.com",
  bucket: "backups",
});

afterEach(async () => {
  await activateLocale("en");
});

describe("Integrations", () => {
  it("shows where backups go, how each is doing, and what routes sit behind", async () => {
    const { container } = renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [r2, fresh] }) },
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Integrations" })).toBeVisible();
    expect(
      within(screen.getByRole("navigation", { name: "Settings" })).getByRole("link", { name: "Integrations" }),
    ).toHaveAttribute("aria-current", "page");
    expect(
      await screen.findByText(
        "2 connected · the services Dockwell builds from, deploys with, routes through and backs up to",
      ),
    ).toBeVisible();

    const bucket = screen.getByRole("article", { name: "r2" });
    expect(within(bucket).getByText("Received a backup 40 min ago")).toBeVisible();
    expect(bucket).toHaveTextContent("Bucket acme-backups at example.r2.cloudflarestorage.com");
    expect(bucket).toHaveTextContent("12 backups, 186 MB");
    expect(within(bucket).getByRole("link", { name: "Manage in Backups" })).toHaveAttribute("href", "/backups");
    // Nothing has proved the new one works, so it doesn't read as healthy.
    expect(within(screen.getByRole("article", { name: "minio" })).getByText("No backup yet")).toBeVisible();
    // With storage connected, more is connected from the section's head.
    expect(screen.queryByRole("article", { name: "S3-compatible storage" })).toBeNull();
    expect(screen.getByRole("button", { name: "Connect storage" })).toBeVisible();

    const cloudflare = screen.getByRole("article", { name: "Cloudflare" });
    expect(within(cloudflare).getByRole("link", { name: "How to route behind it" })).toHaveAttribute(
      "href",
      "https://github.com/Dockwell/dockwell/blob/main/docs/install.md#behind-cloudflare-tunnel-or-another-proxy",
    );
    // What doesn't connect yet is a line, never a card or a panel of its own.
    expect(screen.queryByRole("region", { name: "Coming later" })).toBeNull();
    expect(screen.getByText("Cloud providers come later.")).toBeVisible();
    await expectAccessible(container);
  });

  it("lays every section on one board of columns, a column a card, each with a one-line header (#786)", async () => {
    const { container } = renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => ({ destinations: [r2, fresh, refused] }) },
    });
    const storage = await screen.findByRole("region", { name: "Object storage" });
    await within(storage).findByText("3 buckets");
    const board = container.querySelector(".integrations-board");
    const sections = [...(board?.querySelectorAll(":scope > .integrations-section") ?? [])];
    expect(sections.map((s) => s.querySelector("h2")?.textContent)).toEqual([
      "Git",
      "Object storage",
      "Log and metric drains",
      "Registries",
      "DNS and proxies",
      "Sign-in",
    ]);
    // Git holds GitHub and GitLab, Storage holds three cards, Registries Docker Hub's and GitHub's, DNS Cloudflare's,
    // Hetzner's, the other DNS providers', DigitalOcean's and Vultr's servers, at most four columns, and Sign-in one.
    expect(sections.map((s) => s.getAttribute("data-cards"))).toEqual(["2", "3", "2", "2", "4", "1"]);
    // Each header is its name, how many, and its action, in one line: no sentence under it.
    const head = storage.querySelector(".integrations-head");
    expect(head?.children).toHaveLength(3);
    expect(head).toHaveTextContent("Object storage3 bucketsConnect storage");
  });

  it("says a destination is failing once its newest backup didn't get there, whatever got there before", async () => {
    renderAt("/settings/integrations", { backups: { listBackupDestinations: () => ({ destinations: [refused] }) } });
    const b2 = await screen.findByRole("article", { name: "b2" });
    expect(within(b2).getByText("A backup didn't get here 5 min ago")).toBeVisible();
    expect(within(b2).getByRole("alert")).toHaveTextContent("AccessDenied");
    expect(within(b2).queryByText(/Received a backup/)).toBeNull();
  });

  it("says it's healthy again once a backup gets there after one that didn't", async () => {
    const back = create(BackupDestinationInfoSchema, {
      ...refused,
      lastUpload: timestampFromDate(new Date(Date.now() - 60_000)),
    });
    renderAt("/settings/integrations", { backups: { listBackupDestinations: () => ({ destinations: [back] }) } });
    const b2 = await screen.findByRole("article", { name: "b2" });
    expect(within(b2).getByText("Received a backup 1 min ago")).toBeVisible();
    expect(within(b2).queryByRole("alert")).toBeNull();
  });

  it("counts what's connected once it knows, never none while it reads", async () => {
    let answer: (v: { destinations: (typeof r2)[] }) => void = () => {};
    renderAt("/settings/integrations", {
      backups: { listBackupDestinations: () => new Promise((resolve) => (answer = resolve)) },
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Integrations" })).toBeVisible();
    expect(screen.queryByText(/connected · /)).toBeNull();
    expect(screen.queryByText(/buckets? · /)).toBeNull();
    expect(await screen.findByText("Loading where backups go")).toHaveClass("dw-sr");
    answer({ destinations: [r2] });
    expect(
      await screen.findByText(
        "1 connected · the services Dockwell builds from, deploys with, routes through and backs up to",
      ),
    ).toBeVisible();
  });

  it("counts log drains and offers actions for the affected server and service", async () => {
    const sample = (code: string) => ({
      id: `drn_${code}`,
      name: code,
      kind: "Loki",
      spec: { connection: "logs", allow: [{ service: "svc_web", serviceName: "web", servers: ["srv_shop"] }] },
      servers: [{ code, server: "srv_shop" }],
    });
    renderAt("/settings/integrations", {
      drains: {
        listDrains: () => ({
          drains: ["mask", "checkpoint", "key", "policy", "limit", "loki_blocked", "blocked"].map(sample),
        }),
      },
    });
    expect(await screen.findByText(/^7 connected ·/)).toBeVisible();
    const board = within(screen.getByRole("region", { name: "Log and metric drains" }));
    expect(board.getByRole("button", { name: "Redeploy" })).toBeVisible();
    expect(board.getByRole("button", { name: "Change key" })).toBeVisible();
    expect(board.getByRole("link", { name: "Check storage" })).toHaveAttribute("href", "/servers/srv_shop");
    expect(board.getByText("Loki stopped accepting logs")).toBeVisible();
    expect(board.getByText("Can't save its log position")).toBeVisible();
    expect(board.getByText("Can't mask its secrets")).toBeVisible();
    expect(board.getByRole("heading").parentElement?.parentElement?.querySelectorAll(".dw-tone-critical")).toHaveLength(
      7,
    );
    expect(board.getByText(/did not acknowledge delivery/)).toBeVisible();
    expect(board.getByText(/Network policy/)).toBeVisible();
    expect(board.getByText(/Memory or reader limit/)).toBeVisible();
  });

  it("names the affected server, prioritizes failures and puts best effort in the metadata", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(changed(aServer({ id: "srv_b", name: "east" })), snapshotComplete);
    renderAt("/settings/integrations", {
      servers: { watchServers: watch.stream },
      drains: {
        listDrains: () => ({
          drains: [
            {
              id: "drn_logs",
              name: "multi",
              servers: [
                { server: "srv_a", code: "waiting" },
                { server: "srv_b", code: "key" },
                { server: "srv_c", code: "sending" },
              ],
            },
            { id: "drn_best", name: "fallback", servers: [{ server: "srv_a", code: "api" }] },
            ...[11n, 86400n].map((behindSeconds) => ({
              id: `drn_${behindSeconds}`,
              name: "slow",
              servers: [{ server: "srv_a", code: "sending", behindBytes: 42n, behindSeconds }],
            })),
          ],
        }),
      },
    });
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    expect((await board.findByText("Key refused on east")).closest(".dw-status")).toHaveClass("dw-tone-critical");
    expect(board.getByText("+1 more")).toBeVisible();
    expect(board.getByText("Sending").closest(".dw-status")).toHaveClass("dw-tone-healthy");
    expect(board.getByText(/best effort/).closest(".drain-meta")).not.toBeNull();
    for (const label of ["Behind by 11 s", "Behind by 1 day"]) {
      expect(board.getByText(label).closest(".dw-status")).toHaveClass("dw-tone-warning");
    }
  });

  it("says a server's own sources and their states, with the fix", async () => {
    const row = (name: string, code: string) => ({
      id: `drn_${name}`,
      name,
      kind: "Loki",
      spec: {
        connection: "logs",
        sources: ["system-log", "access-logs"],
        servers: [{ server: "srv_shop", name: "shop" }],
        serverSelector: "pool:web",
      },
      servers: [{ server: "srv_shop", code, behindBytes: code === "journal_gap" ? 1024n : 0n }],
    });
    renderAt("/settings/integrations", {
      drains: {
        listDrains: () => ({
          drains: [
            row("vacuumed", "journal_gap"),
            row("journal", "no_journal"),
            row("ingress", "no_ingress"),
            row("full", "managed_full"),
            row("read", "managed_read"),
            row("rebuilt", "managed_rebuilt"),
            row("adoptions", "managed_adoptions"),
            row("save", "managed_save"),
            row("partial", "unmanaged_limit"),
          ],
        }),
      },
    });
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    expect((await board.findByText("Some lines were lost to a journal vacuum")).closest(".dw-status")).toHaveClass(
      "dw-tone-critical",
    );
    expect(board.getByRole("button", { name: "Raise pace" })).toBeVisible();
    for (const label of [
      "No system log to read",
      "No ingress to log",
      "Reads the first 32 containers by name",
      "Managed container list rebuilt. Unmanaged containers already present send no logs. Recreate them to include them.",
    ]) {
      expect(board.getByText(label).closest(".dw-status")).toHaveClass("dw-tone-warning");
    }
    for (const label of [
      "Managed container list full. Unmasked logs on hold. Remove unused containers in the server terminal",
      "Can't read the managed container list. Unmasked logs on hold. The agent will retry automatically",
      "Adoption record unavailable. Unmasked logs on hold. Check the agent's storage",
      "Can't save the managed container list. Unmasked logs on hold. Restore write access in the server terminal",
    ]) {
      expect(board.getByText(label).closest(".dw-status")).toHaveClass("dw-tone-critical");
    }
    expect(board.getAllByRole("link", { name: "Show server" })).toHaveLength(8);
    expect(board.getAllByText(/System log · Access logs · pool:web/).length).toBe(9);
  });

  it("explains managed container recovery in Simplified Chinese", async () => {
    await activateLocale("zh-CN");
    renderAt("/settings/integrations", {
      drains: {
        listDrains: () => ({
          drains: ["managed_adoptions", "managed_rebuilt"].map((code) => ({
            id: `drn_${code}`,
            name: code,
            kind: "Loki",
            spec: { connection: "logs", sources: ["unmanaged-logs"] },
            servers: [{ server: "srv_shop", code }],
          })),
        }),
      },
    });
    expect(await screen.findByText("接管记录不可用。已暂停发送未经遮盖的日志。请检查代理的存储空间")).toBeVisible();
    expect(
      await screen.findByText("已重建托管容器列表。此前已有的非托管容器不会发送日志。请重新创建这些容器以包含其日志。"),
    ).toBeVisible();
  });

  it("is accessible with a drain of a server's own sources", async () => {
    const { container } = renderAt("/settings/integrations", {
      drains: {
        listDrains: () => ({
          drains: [
            {
              id: "drn_server",
              name: "server-logs",
              kind: "Loki",
              spec: { connection: "logs", sources: ["system-log"], servers: [{ server: "srv_shop", name: "shop" }] },
              servers: [{ server: "srv_shop", code: "journal_gap" }],
            },
          ],
        }),
      },
    });
    await screen.findByText("Some lines were lost to a journal vacuum");
    await expectAccessible(container);
  });

  it("shows a past loss as a dated warning without offering to raise pace", async () => {
    renderAt("/settings/integrations", {
      drains: {
        listDrains: () => ({
          drains: [
            {
              id: "drn_a",
              name: "history",
              kind: "Loki",
              spec: { connection: "logs", sources: ["activity"] },
              servers: [{ code: "pruned", sources: [{ service: "activity", gaps: 12n, gapEnd: 1720000000n }] }],
            },
          ],
        }),
      },
    });
    const warning = await screen.findByText(/12 records expired/);
    expect(warning.closest(".dw-status")).toHaveClass("dw-tone-warning");
    expect(warning.textContent).toMatch(/2024/);
    expect(screen.queryByRole("button", { name: "Raise pace" })).toBeNull();
  });

  it.each([Role.OWNER, Role.ADMIN])(
    "edits a split pair at both saved revisions and explains audit access (%s)",
    async (role) => {
      const user = userEvent.setup();
      const proposed: ProposeChangeRequest[] = [];
      renderAt("/settings/integrations", {
        auth: { getAuthState: () => authState({ user: { ...mira, role } }) },
        connections: {
          listConnections: () => ({
            connections: [{ id: "cnx_l", name: "loki", kind: LinkKind.LOKI, reach: ConnectionReach.EVERY }],
          }),
        },
        resources: {
          listResources: () => ({
            resources: [{ id: "prj_shop", resource: { kind: "project", scope: "org_acme", name: "shop" } }],
          }),
        },
        drains: {
          listDrains: () => ({
            drains: [
              {
                id: "drn_a",
                scope: "org_acme",
                name: "server-logs",
                revision: 3n,
                kind: "Loki",
                spec: { connection: "loki", sources: ["system-log"], pace: 1048576, minLevel: "info" },
              },
              {
                id: "drn_b",
                scope: "org_acme",
                name: "server-logs-events",
                revision: 7n,
                kind: "Loki",
                spec: { connection: "loki", sources: ["activity"], pace: 2097152, minLevel: "info" },
              },
            ],
          }),
          checkDrain: () => ({ servers: [{ code: "passed" }] }),
        },
        changes: {
          proposeChange: (req: ProposeChangeRequest) => {
            proposed.push(req);
            throw new Error("planned");
          },
        },
      });
      const [manage] = await screen.findAllByRole("button", { name: "Manage" });
      if (!manage) throw new Error("Missing drain");
      await user.click(manage);
      const sheet = within(await screen.findByRole("dialog", { name: "server-logs" }));
      expect(sheet.getByRole("switch", { name: /^Activity/ })).toBeChecked();
      const audit = sheet.getByRole("switch", { name: /^Audit log/ });
      expect(sheet.getByText("Sign-ins and all other audited actions")).toBeVisible();
      if (role === Role.ADMIN) {
        expect(audit).toBeDisabled();
        expect(sheet.getByText(/Only the owner/)).toBeVisible();
        return;
      }
      await user.click(audit);
      const review = sheet.getByRole("button", { name: "Review plan" });
      await waitFor(() => expect(review).toBeEnabled(), { timeout: 4000 });
      await user.click(review);
      await waitFor(() => expect(proposed).toHaveLength(1));
      expect(proposed[0]?.edits).toMatchObject([
        { resource: { name: "server-logs" }, baseRevision: 3n },
        {
          resource: { name: "server-logs-events" },
          baseRevision: 7n,
          spec: { kind: { value: { sources: ["activity", "audit-log"], pace: 2097152 } } },
        },
      ]);
    },
  );

  it("says each metric state in the row, with the server to fix", async () => {
    const row = (name: string, status: object) => ({
      id: `drn_${name}`,
      name,
      kind: "OTLP",
      spec: { connection: "otel", sources: ["container-logs", "container-metrics"] },
      servers: [{ server: "srv_shop", code: "sending", ...status }],
    });
    renderAt("/settings/integrations", {
      drains: {
        listDrains: () => ({
          drains: [
            row("cgroups", { metrics: { code: "no_cgroup" } }),
            row("restart", { metrics: { code: "lost", lostMinutes: 12n } }),
            row("ahead", { clockSkewSeconds: 180n, metrics: { code: "sending" } }),
            row("behind", { clockSkewSeconds: -45n, metrics: { code: "sending" } }),
            row("fine", { metrics: { code: "sending" } }),
          ],
        }),
      },
    });
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    for (const label of ["Needs cgroup v2", "Lost 12 minutes of metrics", "Clock 3 min ahead", "Clock 45 s behind"]) {
      expect((await board.findByText(label)).closest(".dw-status")).toHaveClass("dw-tone-warning");
    }
    expect(board.getAllByRole("link", { name: "Show server" })).toHaveLength(3);
    expect(board.getAllByRole("link", { name: "Show server" })[0]).toHaveAttribute("href", "/servers/srv_shop");
    expect(board.getAllByText("OTLP · Logs · Metrics", { exact: false }).length).toBeGreaterThan(0);
    expect(board.getByText("Sending").closest(".dw-status")).toHaveClass("dw-tone-healthy");
  });

  it("sends a server's own sources for every project, on the servers a selector picks (ADR 0141 slice 4a)", async () => {
    const user = userEvent.setup();
    const asked: { sources: string[]; serverSelector?: string; allow?: unknown[] }[] = [];
    const proposed: ProposeChangeRequest[] = [];
    renderAt("/settings/integrations", {
      connections: {
        listConnections: () => ({
          connections: [{ id: "cnx_l", name: "loki", kind: LinkKind.LOKI, reach: ConnectionReach.EVERY }],
        }),
      },
      drains: {
        checkDrain: (req: { sources: string[] }) => {
          asked.push(req);
          return { servers: [{ server: "srv_shop", code: "passed" }] };
        },
      },
      changes: {
        proposeChange: (req: ProposeChangeRequest) => {
          proposed.push(req);
          throw new Error("planned");
        },
      },
      resources: {
        listResources: () => ({
          resources: ["shop", "blog"].map((name) => ({
            id: `prj_${name}`,
            resource: { kind: "project", scope: "org_acme", name },
          })),
        }),
      },
    });
    await user.click(await screen.findByRole("button", { name: "Add drain" }));
    const sheet = within(screen.getByRole("dialog", { name: "Add drain" }));
    await user.selectOptions(sheet.getByLabelText("Connection"), "loki");
    await user.selectOptions(sheet.getByLabelText("Project"), "shop");
    expect(sheet.queryByRole("switch", { name: /^System log/ })).toBeNull();
    await user.selectOptions(sheet.getByLabelText("Project"), "Every project");
    await user.click(sheet.getByRole("switch", { name: /^App logs/ }));
    await user.click(sheet.getByRole("switch", { name: /^System log/ }));
    await user.click(sheet.getByRole("switch", { name: /^Access logs/ }));
    await user.click(sheet.getByRole("switch", { name: /didn't make/ }));
    expect(sheet.getByText("Logs go unmasked. Only containers Dockwell has never managed qualify.")).toBeVisible();
    expect(sheet.getByLabelText("Servers")).toHaveDisplayValue(/^Every server/);
    await waitFor(() => expect(asked.at(-1)?.sources).toEqual(["system-log", "access-logs", "unmanaged-logs"]), {
      timeout: 4000,
    });
    expect(asked.at(-1)?.allow).toEqual([]);
    // The access log's options are under More, masked and without queries by default.
    expect(sheet.queryByLabelText("Client addresses")).toBeNull();
    await user.click(sheet.getByText("More"));
    expect(sheet.getByLabelText("Client addresses")).toHaveDisplayValue("Masked to /24 and /48");
    expect(sheet.getByRole("switch", { name: /^Query strings/ })).not.toBeChecked();
    await user.click(sheet.getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveLength(1));
    const kind = proposed[0]?.edits[0]?.spec?.kind;
    const drain = kind?.case === "drain" ? kind.value : undefined;
    expect(drain?.sources).toEqual(["system-log", "access-logs", "unmanaged-logs"]);
    expect(drain?.allow).toEqual([]);
    expect(drain?.serverSelector).toBe("");
    expect(drain?.clientAddresses).toBe("masked");
    expect(drain?.queryStrings).toBe(false);
    expect(proposed[0]?.edits[0]?.resource?.scope).toBe("org_acme");
  });

  it("shows the servers a saved drain reads, and keeps them unless another choice is made (M3)", async () => {
    const user = userEvent.setup();
    const proposed: ProposeChangeRequest[] = [];
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_a", name: "web-1", labels: { pool: "web" } })),
      changed(aServer({ id: "srv_b", name: "web-2", labels: { pool: "web" } })),
      changed(aServer({ id: "srv_c", name: "db-1" })),
      snapshotComplete,
    );
    renderAt("/settings/integrations", {
      servers: { watchServers: watch.stream },
      connections: {
        listConnections: () => ({
          connections: [{ id: "cnx_l", name: "loki", kind: LinkKind.LOKI, reach: ConnectionReach.EVERY }],
        }),
      },
      drains: {
        listDrains: () => ({
          drains: [
            {
              id: "drn_s",
              name: "server-logs",
              kind: "Loki",
              scope: "org_acme",
              revision: 2n,
              spec: {
                connection: "loki",
                sources: ["system-log"],
                servers: [{ server: "srv_a", name: "web-1", sourceApprovals: { "system-log": 1n } }],
              },
              servers: [{ server: "srv_a", code: "sending" }],
            },
          ],
        }),
        checkDrain: () => ({ servers: [{ server: "srv_a", code: "passed" }] }),
      },
      changes: {
        proposeChange: (req: ProposeChangeRequest) => {
          proposed.push(req);
          throw new Error("planned");
        },
      },
      resources: {
        listResources: () => ({
          resources: ["shop", "blog"].map((name) => ({
            id: `prj_${name}`,
            resource: { kind: "project", scope: "org_acme", name },
          })),
        }),
      },
    });
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    await user.click(await board.findByRole("button", { name: "Manage" }));
    const sheet = within(await screen.findByRole("dialog", { name: "server-logs" }));
    const servers = sheet.getByLabelText("Servers");
    // It reads web-1 alone, as it was planned, though the fleet has three.
    expect(servers).toHaveDisplayValue("web-1");
    await user.click(sheet.getByText("More"));
    await user.selectOptions(sheet.getByLabelText("Pace per server"), String(4 << 20));
    await user.click(sheet.getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveLength(1));
    let kind = proposed[0]?.edits[0]?.spec?.kind;
    let drain = kind?.case === "drain" ? kind.value : undefined;
    expect(drain?.servers.map((s) => s.server)).toEqual(["srv_a"]);
    expect(drain?.serverSelector).toBe("");
    await user.selectOptions(servers, "pool:web");
    await user.click(sheet.getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveLength(2));
    kind = proposed[1]?.edits[0]?.spec?.kind;
    drain = kind?.case === "drain" ? kind.value : undefined;
    expect(drain?.servers).toEqual([]);
    expect(drain?.serverSelector).toBe("pool:web");
  });

  // A saved drain of a server's own sources that lists one server, and the
  // checks its sheet asks.
  const listedDrain = () => {
    const asked: { id?: string; connection?: string; serverSelector?: string; servers?: string[] }[] = [];
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_a", name: "web-1" })),
      changed(aServer({ id: "srv_b", name: "web-2" })),
      changed(aServer({ id: "srv_c", name: "db-1" })),
      snapshotComplete,
    );
    renderAt("/settings/integrations", {
      servers: { watchServers: watch.stream },
      connections: {
        listConnections: () => ({
          connections: [{ id: "cnx_l", name: "loki", kind: LinkKind.LOKI, reach: ConnectionReach.EVERY }],
        }),
      },
      drains: {
        listDrains: () => ({
          drains: [
            {
              id: "drn_s",
              name: "server-logs",
              kind: "Loki",
              scope: "org_acme",
              revision: 2n,
              spec: {
                connection: "loki",
                sources: ["system-log"],
                servers: [{ server: "srv_a", name: "web-1", sourceApprovals: { "system-log": 1n } }],
              },
              servers: [{ server: "srv_a", code: "sending" }],
            },
          ],
        }),
        checkDrain: (req: (typeof asked)[number]) => {
          asked.push(req);
          return { servers: [{ server: "srv_a", code: "passed" }] };
        },
      },
      resources: {
        listResources: () => ({
          resources: ["shop", "blog"].map((name) => ({
            id: `prj_${name}`,
            resource: { kind: "project", scope: "org_acme", name },
          })),
        }),
      },
    });
    return asked;
  };

  it("checks an edited scope as the form, not as saved (R12)", async () => {
    const user = userEvent.setup();
    const asked = listedDrain();
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    await user.click(await board.findByRole("button", { name: "Manage" }));
    const sheet = within(await screen.findByRole("dialog", { name: "server-logs" }));
    await waitFor(() => expect(asked.at(-1)?.id).toBe("drn_s"), { timeout: 4000 });
    expect(asked.at(-1)?.connection ?? "").toBe("");
    await user.selectOptions(sheet.getByLabelText("Servers"), "*");
    await user.click(sheet.getByRole("button", { name: "Check" }));
    // Every server now, named, as the drain lists its servers.
    await waitFor(() => expect(asked.at(-1)?.connection).toBe("loki"), { timeout: 4000 });
    expect(asked.at(-1)?.servers).toEqual(["srv_a", "srv_b", "srv_c"]);
  });

  it("keeps a listed drain's servers when another field is checked (round 3)", async () => {
    const user = userEvent.setup();
    const asked = listedDrain();
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    await user.click(await board.findByRole("button", { name: "Manage" }));
    const sheet = within(await screen.findByRole("dialog", { name: "server-logs" }));
    await waitFor(() => expect(asked.at(-1)?.id).toBe("drn_s"), { timeout: 4000 });
    await user.click(sheet.getByRole("switch", { name: /Access logs/ }));
    await user.click(sheet.getByRole("button", { name: "Check" }));
    await waitFor(() => expect(asked.at(-1)?.connection).toBe("loki"), { timeout: 4000 });
    expect(asked.at(-1)?.servers).toEqual(["srv_a"]);
    expect(asked.at(-1)?.serverSelector ?? "").toBe("");
  });

  it("checks a new connection through a server the drain reads from (M4)", async () => {
    const user = userEvent.setup();
    const checked: { server?: string }[] = [];
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_c", name: "db-1" })),
      changed(aServer({ id: "srv_a", name: "web-1", labels: { pool: "web" } })),
      snapshotComplete,
    );
    renderAt("/settings/integrations", {
      servers: { watchServers: watch.stream },
      connections: {
        listConnections: () => ({ connections: [] }),
        checkConnection: (req: { server?: string }) => {
          checked.push(req);
          return { passed: true };
        },
      },
      resources: {
        listResources: () => ({
          resources: ["shop", "blog"].map((name) => ({
            id: `prj_${name}`,
            resource: { kind: "project", scope: "org_acme", name },
          })),
        }),
      },
    });
    await user.click(await screen.findByRole("button", { name: "Add drain" }));
    const sheet = within(screen.getByRole("dialog", { name: "Add drain" }));
    await user.selectOptions(sheet.getByLabelText("Project"), "Every project");
    await user.click(sheet.getByRole("switch", { name: /^App logs/ }));
    await user.click(sheet.getByRole("switch", { name: /^System log/ }));
    await user.selectOptions(sheet.getByLabelText("Servers"), "pool:web");
    await user.type(sheet.getByLabelText("Ingest URL"), "https://logs.example.org/loki/api/v1/push");
    await waitFor(() => expect(checked.at(-1)?.server).toBe("srv_a"), { timeout: 4000 });
  });

  it("sends metrics to OTLP by default and states the series before review", async () => {
    const user = userEvent.setup();
    const asked: { sources: string[] }[] = [];
    renderAt("/settings/integrations", {
      connections: {
        listConnections: () => ({
          connections: [
            { id: "cnx_o", name: "otel", kind: LinkKind.OTLP, reach: ConnectionReach.EVERY },
            { id: "cnx_l", name: "loki", kind: LinkKind.LOKI, reach: ConnectionReach.EVERY },
          ],
        }),
      },
      drains: {
        checkDrain: (req: { sources: string[] }) => {
          asked.push(req);
          return {
            servers: [{ server: "srv_shop", code: "passed" }],
            series: req.sources.some((s) => s.endsWith("-metrics"))
              ? { total: 738, servers: 3, hosts: 418, apps: 320 }
              : undefined,
          };
        },
      },
    });
    await user.click(await screen.findByRole("button", { name: "Add drain" }));
    const sheet = within(screen.getByRole("dialog", { name: "Add drain" }));
    await user.selectOptions(sheet.getByLabelText("Connection"), "otel");
    expect(sheet.getByRole("switch", { name: /Metrics/ })).toBeChecked();
    expect(
      await sheet.findByText("About 740 series from 3 servers: 420 for hosts, 320 for apps.", {}, { timeout: 4000 }),
    ).toBeVisible();
    expect(asked.at(-1)?.sources).toContain("container-metrics");
    await user.selectOptions(sheet.getByLabelText("Connection"), "loki");
    expect(sheet.getByRole("switch", { name: /Metrics/ })).not.toBeChecked();
    expect(sheet.getByRole("switch", { name: /Metrics/ })).toBeDisabled();
    expect(sheet.getByText("Loki takes logs only.")).toBeVisible();
    expect(sheet.queryByText(/series from/)).toBeNull();
  });

  it("offers Datadog, syslog and JSON lines with their parts, and says what each means (ADR 0141 slice 3)", async () => {
    const user = userEvent.setup();
    const checked: Record<string, unknown>[] = [];
    const proposed: ProposeChangeRequest[] = [];
    renderAt("/settings/integrations", {
      connections: {
        listConnections: () => ({
          connections: [
            { id: "cnx_d", name: "datadog", kind: LinkKind.DATADOG, reach: ConnectionReach.EVERY },
            { id: "cnx_s", name: "papertrail", kind: LinkKind.SYSLOG, reach: ConnectionReach.EVERY },
          ],
        }),
        checkConnection: (req: Record<string, unknown>) => {
          checked.push(req);
          return { passed: true };
        },
      },
      drains: {
        checkDrain: (req: { sources: string[] }) => ({
          servers: [{ server: "srv_shop", code: "passed" }],
          series: req.sources.some((s) => s.endsWith("-metrics"))
            ? { total: 738, servers: 3, hosts: 418, apps: 320 }
            : undefined,
        }),
      },
      changes: {
        proposeChange: (req: ProposeChangeRequest) => {
          proposed.push(req);
          return { change: create(ChangeSchema, { id: "chg_1", state: ChangeState.PLANNED }) };
        },
      },
    });
    await user.click(await screen.findByRole("button", { name: "Add drain" }));
    const sheet = within(screen.getByRole("dialog", { name: "Add drain" }));
    // A saved Datadog connection: metrics, stated with Datadog's bill.
    await user.selectOptions(sheet.getByLabelText("Connection"), "datadog");
    const metricsSwitch = sheet.getByRole("switch", { name: /Metrics/ });
    expect(metricsSwitch).not.toBeDisabled();
    // Server metrics alone are on for every project: Datadog bills each series.
    if (metricsSwitch.getAttribute("aria-checked") !== "true") await user.click(metricsSwitch);
    expect(
      await sheet.findByText(/Datadog bills these as about 740 custom metrics\./, {}, { timeout: 4000 }),
    ).toBeVisible();
    // Syslog: logs alone, and best effort said plainly.
    await user.selectOptions(sheet.getByLabelText("Connection"), "papertrail");
    expect(sheet.getByRole("switch", { name: /Metrics/ })).toBeDisabled();
    expect(sheet.getByText("Syslog takes logs only.")).toBeVisible();
    expect(
      sheet.getByText("Syslog has no receipt. Lines in flight when the connection drops can be lost."),
    ).toBeVisible();
    // A new connection: each provider fills its kind's parts.
    await user.selectOptions(sheet.getByLabelText("Connection"), "");
    await user.selectOptions(sheet.getByLabelText("Provider"), "datadog");
    expect(sheet.getByLabelText("Site")).toHaveValue("datadoghq.com");
    await user.selectOptions(sheet.getByLabelText("Site"), "datadoghq.eu");
    await user.type(sheet.getByLabelText("API key"), "the-key");
    await waitFor(
      () => expect(checked.at(-1)).toMatchObject({ datadog: { site: "datadoghq.eu", apiKey: "the-key" } }),
      {
        timeout: 4000,
      },
    );
    expect(sheet.getByText("Container metrics are off: Datadog bills each series.")).toBeVisible();
    await user.selectOptions(sheet.getByLabelText("Provider"), "betterstack");
    expect(sheet.getByLabelText("Host")).toHaveValue("in.logs.betterstack.com");
    expect(sheet.getByLabelText("TLS port")).toHaveValue(6514);
    await user.type(sheet.getByLabelText("Source token"), "tok");
    await waitFor(
      () =>
        expect(checked.at(-1)).toMatchObject({
          syslog: { host: "in.logs.betterstack.com", port: 6514, token: "tok", tokenElement: "logtail@11993" },
        }),
      { timeout: 4000 },
    );
    await user.selectOptions(sheet.getByLabelText("Provider"), "papertrail");
    expect(sheet.queryByLabelText("Source token")).toBeNull();
    await user.selectOptions(sheet.getByLabelText("Provider"), "jsonl");
    await user.type(sheet.getByLabelText("URL"), "https://sink.example.com/in");
    await user.type(sheet.getByLabelText("Header value"), "Bearer t");
    await user.type(sheet.getByLabelText("Signing secret"), "sign");
    await waitFor(
      () =>
        expect(checked.at(-1)).toMatchObject({
          httpsJson: { url: "https://sink.example.com/in", header: "Authorization", value: "Bearer t", secret: "sign" },
        }),
      { timeout: 4000 },
    );
    expect(proposed).toHaveLength(0);
  });

  it("checks a new connection for what its drain sends: metrics alone when logs are off (M3)", async () => {
    const user = userEvent.setup();
    const checked: { drainSources?: string[]; httpsJson?: unknown }[] = [];
    renderAt("/settings/integrations", {
      connections: {
        listConnections: () => ({ connections: [] }),
        checkConnection: (req: { drainSources?: string[] }) => {
          checked.push(req);
          return { passed: true };
        },
      },
    });
    await user.click(await screen.findByRole("button", { name: "Add drain" }));
    const sheet = within(screen.getByRole("dialog", { name: "Add drain" }));
    await user.selectOptions(sheet.getByLabelText("Provider"), "jsonl");
    await user.type(sheet.getByLabelText("URL"), "https://sink.example.com/in");
    await waitFor(() => expect(checked.at(-1)?.drainSources).toContain("container-logs"), { timeout: 4000 });
    const metricsSwitch = sheet.getByRole("switch", { name: /Metrics/ });
    if (metricsSwitch.getAttribute("aria-checked") !== "true") await user.click(metricsSwitch);
    await user.click(sheet.getByRole("switch", { name: "App logs" }));
    await waitFor(
      () => {
        const sources = checked.at(-1)?.drainSources ?? [];
        expect(sources).not.toContain("container-logs");
        expect(sources).toContain("container-metrics");
      },
      { timeout: 4000 },
    );
  });

  it("asks a signing-only JSON lines connection for its signing secret on Change key (M4)", async () => {
    const user = userEvent.setup();
    const proposed: ProposeChangeRequest[] = [];
    renderAt("/settings/integrations", {
      connections: {
        listConnections: () => ({
          connections: [
            {
              id: "cnx_j",
              name: "sink",
              kind: LinkKind.HTTPS_JSON,
              reach: ConnectionReach.EVERY,
              revision: 3n,
              endpoint: "https://sink.example.com/in",
              drainSigns: true,
            },
          ],
        }),
      },
      drains: {
        listDrains: () => ({
          drains: [
            {
              id: "drn_j",
              name: "lines",
              kind: "JSON lines",
              spec: { connection: "sink", sources: ["container-logs"] },
              servers: [{ server: "srv_a", code: "key" }],
            },
          ],
        }),
      },
      changes: {
        proposeChange: (req: ProposeChangeRequest) => {
          proposed.push(req);
          throw new Error("planned");
        },
      },
    });
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    await user.click(await board.findByRole("button", { name: "Change key" }));
    const rotation = within(await screen.findByRole("dialog", { name: "Change key" }));
    expect(rotation.queryByLabelText("Header value")).toBeNull();
    await user.type(rotation.getByLabelText("Signing secret"), "new-secret");
    await user.click(rotation.getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveLength(1));
    const kind = proposed[0]?.edits[0]?.spec?.kind;
    expect(kind?.case === "connection" && kind.value.httpsJson).toMatchObject({ secret: "new-secret", value: "" });
  });

  it("says a syslog drain is best effort, and a dropped connection as lines that may not have arrived", async () => {
    renderAt("/settings/integrations", {
      drains: {
        listDrains: () => ({
          drains: [
            {
              id: "drn_sys",
              name: "papertrail",
              kind: "Syslog",
              host: "logs5.papertrailapp.com:6514",
              spec: { connection: "papertrail", sources: ["container-logs"] },
              servers: [{ server: "srv_a", code: "gap" }],
            },
          ],
        }),
      },
    });
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    expect(await board.findByText("Some lines may not have arrived")).toBeVisible();
    expect(board.getByText(/best effort/).closest(".drain-meta")).not.toBeNull();
  });

  it("editing a drain keeps what it sends, and checks a changed selection as a form", async () => {
    const user = userEvent.setup();
    const proposed: (string[] | undefined)[] = [];
    const checks: { id: string; allow: unknown[] }[] = [];
    const drain = (name: string, sources: string[]) => ({
      id: `drn_${name}`,
      name,
      kind: "OTLP",
      revision: 3n,
      scope: "org_1",
      spec: {
        connection: "otel",
        sources,
        pace: 1048576,
        allow: ["svc_web", "svc_api"].map((service) => ({
          service,
          serviceName: service.slice(4),
          servers: ["srv_shop"],
        })),
      },
      servers: [{ server: "srv_shop", code: "sending" }],
    });
    renderAt("/settings/integrations", {
      connections: {
        listConnections: () => ({
          connections: [{ id: "cnx_o", name: "otel", kind: LinkKind.OTLP, reach: ConnectionReach.EVERY }],
        }),
      },
      services: {
        listServices: () => ({
          services: ["web", "api"].map((name) => ({
            id: `svc_${name}`,
            resource: { kind: "service", name, scope: "env_1" },
          })),
        }),
      },
      resources: {
        listResources: () => ({
          resources: [
            { id: "prj_1", displayName: "shop", resource: { kind: "project", name: "shop", scope: "org_1" } },
            { id: "env_1", resource: { kind: "environment", name: "production", scope: "prj_1" } },
          ],
        }),
      },
      drains: {
        listDrains: () => ({ drains: [drain("apps", ["container-metrics"]), drain("hosts", ["host-metrics"])] }),
        checkDrain: (req: { id: string; allow: unknown[] }) => {
          checks.push(req);
          return { servers: [{ server: "srv_shop", code: "passed" }] };
        },
      },
      changes: {
        proposeChange: (req: ProposeChangeRequest) => {
          const kind = req.edits[0]?.spec?.kind;
          proposed.push(kind?.case === "drain" ? kind.value.sources : undefined);
          throw new Error("planned");
        },
      },
    });
    const board = within(await screen.findByRole("region", { name: "Log and metric drains" }));
    for (const [name, sources] of [
      ["apps", ["container-metrics"]],
      ["hosts", ["host-metrics"]],
    ] as const) {
      const row = (await board.findByText(name)).closest(".drain-row") as HTMLElement;
      await user.click(within(row).getByRole("button", { name: "Manage" }));
      const sheet = within(await screen.findByRole("dialog", { name }));
      // Pace is under More.
      await user.click(sheet.getByText("More"));
      await user.selectOptions(sheet.getByLabelText("Pace per server"), String(4 << 20));
      await user.click(sheet.getByRole("button", { name: "Review plan" }));
      await waitFor(() => expect(proposed.length).toBeGreaterThan(0));
      expect(proposed.at(-1)).toEqual(sources);
      if (name === "apps") {
        await waitFor(() => expect(checks.some((c) => c.id === "drn_apps")).toBe(true));
        await user.click(sheet.getByRole("switch", { name: /api$/ }));
        await waitFor(() => expect(checks.at(-1)?.id).toBe(""), { timeout: 4000 });
        expect(checks.at(-1)?.allow).toHaveLength(1);
      }
      await user.click(sheet.getByRole("button", { name: "Cancel" }));
      proposed.length = 0;
    }
  });

  it("offers one Redeploy and requires a choice for multiple services", async () => {
    const user = userEvent.setup();
    renderAt("/settings/integrations", {
      drains: {
        listDrains: () => ({
          drains: [
            {
              id: "drn_logs",
              name: "logs",
              servers: [{ server: "srv_a", code: "ambiguous" }],
              spec: {
                allow: ["web", "worker"].map((service) => ({ service, serviceName: service, servers: ["srv_a"] })),
              },
            },
          ],
        }),
      },
    });
    await user.click(await screen.findByRole("button", { name: "Redeploy" }));
    const sheet = within(await screen.findByRole("dialog", { name: "Redeploy" }));
    expect(sheet.getByRole("button", { name: "Redeploy" })).toBeDisabled();
    await user.selectOptions(sheet.getByLabelText("Service"), "worker");
    expect(sheet.getByRole("button", { name: "Redeploy" })).toBeEnabled();
  });

  it("detects a private destination and offers a custom pace alongside presets", async () => {
    const user = userEvent.setup();
    renderAt("/settings/integrations", {
      connections: { checkConnection: () => ({ passed: true, code: "private", words: "Reachable" }) },
    });
    await user.click(await screen.findByRole("button", { name: "Add drain" }));
    const sheet = within(screen.getByRole("dialog", { name: "Add drain" }));
    await user.click(sheet.getByText("More"));
    const pace = sheet.getByLabelText("Pace per server");
    expect(pace).toHaveDisplayValue("1 MiB/s");
    await user.selectOptions(pace, "custom");
    expect(sheet.getByLabelText("Custom pace (KiB/s)")).toHaveValue(1024);
    await user.type(sheet.getByLabelText("Ingest URL"), "https://logs.example.org");
    await sheet.findByText("Reachable", {}, { timeout: 4000 });
    expect(sheet.getByText(/Private destination/)).toBeVisible();
    expect(sheet.queryByLabelText("Request approval for a private destination")).toBeNull();
  });

  it("connects S3-compatible storage through the connection sheet", async () => {
    const user = userEvent.setup();
    renderAt("/settings/integrations", { backups: { listBackupDestinations: () => ({ destinations: [] }) } });
    expect(
      await screen.findByText(
        "0 connected · the services Dockwell builds from, deploys with, routes through and backs up to",
      ),
    ).toBeVisible();
    await user.click(
      within(screen.getByRole("article", { name: "S3-compatible storage" })).getByRole("button", { name: "Connect" }),
    );
    const sheet = await screen.findByRole("dialog", { name: "Add a connection" });
    expect(within(sheet).getByRole("textbox", { name: "Bucket" })).toBeVisible();
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toBeDisabled();
  });

  it("counts an S3 connection paired with a backup destination once, alongside unpaired connections", async () => {
    const conn = create(ConnectionInfoSchema, {
      id: "cnx_1",
      name: "r2-backups",
      displayName: "Cloudflare R2 · acme-backups",
      kind: LinkKind.S3,
      endpoint: "https://example.r2.cloudflarestorage.com",
      region: "auto",
      bucket: "acme-backups",
      reach: ConnectionReach.UNSPECIFIED,
    });
    const appConn = create(ConnectionInfoSchema, {
      id: "cnx_2",
      name: "uploads",
      displayName: "Uploads",
      kind: LinkKind.S3,
      endpoint: "https://s3.us-east-1.amazonaws.com",
      region: "us-east-1",
      bucket: "site-uploads",
      reach: ConnectionReach.EVERY,
    });
    const pairedDest = create(BackupDestinationInfoSchema, {
      ...r2,
      name: "r2-backups",
      connection: "r2-backups",
    });
    renderAt("/settings/integrations", {
      connections: { listConnections: () => ({ connections: [conn, appConn] }) },
      backups: { listBackupDestinations: () => ({ destinations: [pairedDest] }) },
    });
    const storage = await screen.findByRole("region", { name: "Object storage" });
    expect(await within(storage).findByText("2 buckets")).toBeVisible();
    expect(
      screen.getByText("2 connected · the services Dockwell builds from, deploys with, routes through and backs up to"),
    ).toBeVisible();
    const backed = within(storage).getByRole("article", { name: "r2-backups" });
    expect(within(backed).getByText("12 backups, 186 MB")).toBeVisible();
    expect(within(backed).getByRole("link", { name: "Manage" })).toHaveAttribute("href", "/connections/r2-backups");
    expect(within(backed).queryByRole("button", { name: "Use as a connection" })).toBeNull();
  });

  it("offers Use as a connection on a standalone legacy destination, gated on install admin", async () => {
    const user = userEvent.setup();
    const asked: UseDestinationAsConnectionRequest[] = [];
    renderAt("/settings/integrations", {
      backups: {
        listBackupDestinations: () => ({ destinations: [r2] }),
        useDestinationAsConnection: (req) => {
          asked.push(req);
          return {
            connection: "r2",
            change: create(ChangeSchema, { id: "chg_use", state: ChangeState.PLANNED, plan: { fingerprint: "abc" } }),
          };
        },
      },
      changes: { watchChange: feed<WatchChangeResponse>().stream, discardChange: () => ({}) },
    });
    const card = await screen.findByRole("article", { name: "r2" });
    await user.click(within(card).getByRole("button", { name: "Use as a connection" }));
    await waitFor(() => expect(asked).toEqual([expect.objectContaining({ destination: "r2" })]));
  });

  it("keeps Use as a connection disabled below an install admin", async () => {
    renderAt("/settings/integrations", {
      auth: {
        getAuthState: () =>
          authState({
            user: { ...mira, role: Role.UNSPECIFIED },
            grants: [{ projectId: "prj_1", role: Role.DEVELOPER }],
          }),
      },
      backups: { listBackupDestinations: () => ({ destinations: [r2] }) },
    });
    const card = await screen.findByRole("article", { name: "r2" });
    expect(within(card).getByRole("button", { name: "Use as a connection" })).toHaveAttribute("aria-disabled", "true");
  });

  it("is a section of Settings on a phone", async () => {
    onPhone();
    renderAt("/settings/integrations", { backups: { listBackupDestinations: () => ({ destinations: [r2] }) } });
    expect(await screen.findByRole("heading", { level: 1, name: "Integrations" })).toBeVisible();
    expect(screen.getByRole("link", { name: "Back" })).toHaveAttribute("href", "/settings");
    expect(await screen.findByRole("article", { name: "r2" })).toBeVisible();
    // The phone's header keeps its subtitle short so it doesn't clip mid-sentence (F18).
    expect(screen.getByText("1 connected")).toBeVisible();
    expect(screen.getByRole("link", { name: "Variables" })).toHaveAttribute("href", "/variables");
  });

  it("sizes each integrations section to its own cards instead of stretching to taller neighbours (#1073, G4)", () => {
    const css = readFileSync(resolve(import.meta.dirname, "Settings.css"), "utf8");
    expect(css).toMatch(/\.integrations-board\s*\{[^}]*align-items:\s*start;/);
    expect(css).toMatch(/\.integrations-card-text\s*\{[^}]*min-height:\s*60px;/);
  });

  it("speaks Simplified Chinese", async () => {
    await activateLocale("zh-CN");
    renderAt("/settings/integrations", { backups: { listBackupDestinations: () => ({ destinations: [r2] }) } });
    expect(await screen.findByRole("heading", { level: 1, name: "集成" })).toBeVisible();
    expect(await screen.findByText("云服务商将在之后推出。")).toBeVisible();
  });

  it("shows a short Chinese count in the phone header", async () => {
    onPhone();
    await activateLocale("zh-CN");
    renderAt("/settings/integrations", { backups: { listBackupDestinations: () => ({ destinations: [r2] }) } });
    expect(await screen.findByRole("heading", { level: 1, name: "集成" })).toBeVisible();
    expect(await screen.findByText("已连接 1 个")).toBeVisible();
  });
});
