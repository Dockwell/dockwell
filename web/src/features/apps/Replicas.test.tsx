// SPDX-License-Identifier: AGPL-3.0-only

import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import type {
  GetServicePlacementRequest,
  RelocateServiceRequest,
  ScaleServiceRequest,
  WatchServersResponse,
} from "@dockwell/api";
import { cleanup, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { anApp, ENV, places, SERVER } from "../../test/apps";
import { webPlanned } from "../../test/changes";
import { type Api, feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const hz1 = aServer({ id: SERVER, name: "hz-1" });
const hz2 = aServer({ id: "srv_2", name: "hz-2" });
const hz3 = aServer({ id: "srv_3", name: "hz-3", cordoned: true });
const web = anApp("web", "nginx:1.27");

function api(more: Partial<NonNullable<Api["services"]>>, ...servers: ReturnType<typeof aServer>[]): Api {
  const watch = feed<WatchServersResponse>();
  watch.push(...servers.map(changed), snapshotComplete);
  return {
    resources: places(),
    services: { listServices: () => ({ services: [web] }), listServiceRevisions: () => ({ revisions: [] }), ...more },
    servers: { watchServers: watch.stream },
  };
}

/** Where web runs, as the scheduler reads it: on hz-1 alone, or on two once asked for two. */
function placement(req: GetServicePlacementRequest) {
  const two = req.replicas === 2;
  return {
    serviceId: web.id,
    name: "web",
    servers: [
      {
        serverId: SERVER,
        serverName: "hz-1",
        replica: true,
        chosen: true,
        eligible: true,
        reason: "runs a replica already",
      },
      {
        serverId: "srv_2",
        serverName: "hz-2",
        chosen: two,
        eligible: true,
        reason: two ? "no replica of web yet, 41% memory free, 80% CPU free" : "may take one",
      },
      { serverId: "srv_3", serverName: "hz-3", cordoned: true, reason: "cordoned" },
    ],
    // In pool:web only hz-1 may run it, so 2 don't fit there.
    eligible: req.selector === "pool:web" ? 1 : 2,
    pools: ["web"],
    refusal:
      req.selector === "pool:web" && req.replicas === 2
        ? "web asks for 2 replicas, one on each server, and 1 server may take one, so it can't run 2. Ask for 1, or add a server in pool:web"
        : "",
  };
}

describe("an app's replicas", () => {
  it("isn't there with one server", async () => {
    renderAt("/apps/svc_web", api({ getServicePlacement: () => fail() }, hz1));
    await screen.findByRole("region", { name: "What runs" });
    expect(screen.queryByRole("region", { name: "Replicas" })).not.toBeInTheDocument();
  });

  it("reviews a move only after selecting an eligible destination", async () => {
    const asked: RelocateServiceRequest[] = [];
    const user = userEvent.setup();
    renderAt(
      "/apps/svc_web",
      api(
        {
          getServicePlacement: (req) => ({
            ...placement(req),
            canMoveData: true,
            pinnedBecause: "web keeps data on its server",
          }),
          relocateService: (req) => {
            asked.push(req);
            return {};
          },
        },
        hz1,
        hz2,
        hz3,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    await user.click(await within(panel).findByRole("button", { name: /^Move$/ }));
    const select = within(panel).getByRole("combobox", { name: "Destination server" });
    expect(within(select).queryByRole("option", { name: "hz-3" })).not.toBeInTheDocument();
    const review = within(panel).getByRole("button", { name: "Review move" });
    expect(review).toBeDisabled();
    await user.selectOptions(select, "srv_2");
    await user.click(review);
    await waitFor(() => expect(asked).toHaveLength(1));
    expect(asked[0]).toMatchObject({ id: web.id, targetServerId: "srv_2" });
  });

  async function reviewRefusedCacheMove(reason: string, details: Record<string, string> = {}) {
    const user = userEvent.setup();
    const placements: ScaleServiceRequest[] = [];
    renderAt(
      "/apps/svc_web",
      api(
        {
          getServicePlacement: (req) => ({ ...placement(req), canMoveData: true }),
          relocateService: () => {
            throw new ConnectError("The cache cannot move", Code.FailedPrecondition, {
              "Dockwell-Error": reason,
              ...details,
            });
          },
          scaleService: (req) => {
            placements.push(req);
            return { change: webPlanned() };
          },
        },
        hz1,
        hz2,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    await user.click(await within(panel).findByRole("button", { name: /^Move$/ }));
    await user.selectOptions(within(panel).getByRole("combobox", { name: "Destination server" }), "srv_2");
    await user.click(within(panel).getByRole("button", { name: "Review move" }));
    return { user, placements };
  }

  it("opens database replicas when a database still has a read replica", async () => {
    await reviewRefusedCacheMove("fleet_move_replica");
    expect(await screen.findByRole("link", { name: "Open database replicas" })).toHaveAttribute(
      "href",
      "/databases/svc_web#replicas",
    );
    expect(
      screen.getByText("This database has a read replica. Review promotion before moving its data."),
    ).toBeVisible();
  });

  it("opens the reader server's updates when its agent can't check a cache move", async () => {
    await reviewRefusedCacheMove("fleet_move_cache_agent", {
      "Dockwell-Server": "srv_2",
      "Dockwell-Server-Name": "hz-2",
    });
    expect(await screen.findByText(/^The agent on hz-2 can't check the cache/)).toBeVisible();
    expect(await screen.findByRole("link", { name: "Open server updates" })).toHaveAttribute(
      "href",
      "/servers/srv_2/updates",
    );
  });

  it("opens the disconnected reader server", async () => {
    await reviewRefusedCacheMove("fleet_move_cache_agent", {
      "Dockwell-Server": "srv_2",
      "Dockwell-Server-Name": "hz-2",
      "Dockwell-Server-Offline": "true",
    });
    expect(await screen.findByRole("link", { name: /^Open server$/ })).toHaveAttribute("href", "/servers/srv_2");
    expect(screen.getByText(/^hz-2 is disconnected/)).toBeVisible();
  });

  it("reviews a fresh move to the original server when move back can't restore the endpoint", async () => {
    const user = userEvent.setup();
    const asked: RelocateServiceRequest[] = [];
    renderAt(
      "/apps/svc_web",
      api(
        {
          getServicePlacement: (req) => ({
            ...placement(req),
            canMoveData: true,
            moveBackChangeId: "chg_previous",
            moveBackUntil: timestampFromDate(new Date(Date.now() + 86_400_000)),
          }),
          relocateService: (req) => {
            asked.push(req);
            if (req.moveBackChangeId) {
              throw new ConnectError("The original endpoint cannot serve the readers", Code.FailedPrecondition, {
                "Dockwell-Error": "fleet_move_cache_return",
                "Dockwell-Target": "hz-2",
                "Dockwell-Target-Id": "srv_2",
              });
            }
            return { change: webPlanned() };
          },
        },
        hz1,
        hz2,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    await user.click(await within(panel).findByRole("button", { name: "Move back" }));
    await user.click(await screen.findByRole("button", { name: "Review a new move" }));
    await waitFor(() =>
      expect(asked).toMatchObject([
        { id: web.id, moveBackChangeId: "chg_previous", targetServerId: "" },
        { id: web.id, moveBackChangeId: "", targetServerId: "srv_2" },
      ]),
    );
  });

  it("offers to review moving the cache's default-user reader first", async () => {
    const { user, placements } = await reviewRefusedCacheMove("fleet_move_cache_default_user", {
      "Dockwell-Reader": "reader",
      "Dockwell-Reader-Id": "svc_reader",
      "Dockwell-Environment": ENV,
      "Dockwell-Target": "hz-2",
      "Dockwell-Target-Id": "srv_2",
      "Dockwell-Cache": "web",
    });
    const action = await screen.findByRole("button", { name: "Review moving reader to hz-2" });
    expect(screen.getByRole("link", { name: "reader" })).toHaveAttribute("href", "/apps/svc_reader");
    await user.click(action);
    await waitFor(() =>
      expect(placements).toMatchObject([
        {
          id: "svc_reader",
          serverIds: ["srv_2"],
          summary: "Run reader on hz-2 so it can reach web on the same server after the cache moves",
        },
      ]),
    );
  });

  // A way here to move it, as a plan note's Move shared-db, opens Move once, and leaves the address as it was
  // (the re-check's R7).
  it("opens Move from a link that asks for it", async () => {
    const { router } = renderAt(
      "/apps/svc_web?add=move",
      api(
        {
          getServicePlacement: (req) => ({
            ...placement(req),
            canMoveData: true,
            pinnedBecause: "web keeps data on its server",
          }),
        },
        hz1,
        hz2,
        hz3,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    expect(await within(panel).findByRole("combobox", { name: "Destination server" })).toBeVisible();
    await waitFor(() => expect(router.state.location.search).toEqual({}));
  });

  // With nowhere to move it, the link says so, not an empty Move (the third check's nit).
  it("says why when a link asks to move it and nowhere can take it", async () => {
    renderAt(
      "/apps/svc_web?add=move",
      api(
        {
          getServicePlacement: (req) => ({
            ...placement(req),
            canMoveData: true,
            pinnedBecause: "web keeps data on its server",
            servers: placement(req).servers.map((s) => ({ ...s, eligible: false })),
          }),
        },
        hz1,
        hz2,
        hz3,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    expect(await within(panel).findByRole("status")).toHaveTextContent(
      "No other server can take web now, so it can't move. Each server below says why.",
    );
    expect(within(panel).queryByRole("combobox", { name: "Destination server" })).toBeNull();
  });

  // Data Dockwell can't move is said as such, not blamed on the servers (the fourth check's N2).
  it("says its data can't move when a link asks to move it", async () => {
    renderAt(
      "/apps/svc_web?add=move",
      api({ getServicePlacement: (req) => ({ ...placement(req), canMoveData: false }) }, hz1, hz2, hz3),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    expect(await within(panel).findByRole("status")).toHaveTextContent(
      "Dockwell can't move web's data, which isn't in volumes it manages, so it can't move.",
    );
  });

  it("says why each server takes one, stops at what fits, and plans a scale", async () => {
    const asked: ScaleServiceRequest[] = [];
    renderAt(
      "/apps/svc_web",
      api(
        {
          getServicePlacement: placement,
          scaleService: (req) => {
            asked.push(req);
            return {};
          },
        },
        hz1,
        hz2,
        hz3,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    await within(panel).findByText("Pinned to 1 server");
    await userEvent.click(within(panel).getByRole("radio", { name: "Auto" }));
    await userEvent.click(within(panel).getByRole("button", { name: "More replicas" }));
    await within(panel).findByText("no replica of web yet, 41% memory free, 80% CPU free");
    expect(within(panel).getByText("Gains a replica")).toBeInTheDocument();
    // Two servers may run it, so the count stops at 2.
    expect(within(panel).getByRole("button", { name: "More replicas" })).toBeDisabled();
    await userEvent.click(within(panel).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(asked).toHaveLength(1));
    expect(asked[0]?.replicas).toBe(2);
    expect(asked[0]?.serverIds).toEqual([]);
  });

  it("refuses what a pool can't hold, with the count that fits a click away", async () => {
    renderAt("/apps/svc_web", api({ getServicePlacement: placement }, hz1, hz2, hz3));
    const panel = await screen.findByRole("region", { name: "Replicas" });
    await userEvent.click(await within(panel).findByRole("radio", { name: "Auto" }));
    await userEvent.click(within(panel).getByRole("button", { name: "More replicas" }));
    await userEvent.click(within(panel).getByRole("radio", { name: "Pool" }));
    const refused = await within(panel).findByText("The servers it may run on hold 1 replica.");
    expect(refused).toBeInTheDocument();
    expect(within(panel).getByRole("button", { name: "Review plan" })).toBeDisabled();
    await userEvent.click(within(panel).getByRole("button", { name: "Use 1" }));
    await waitFor(() => expect(within(panel).queryByText("The servers it may run on hold 1 replica.")).toBeNull());
  });

  it("keeps a selector that isn't a pool as it was set, through a change of count", async () => {
    const asked: ScaleServiceRequest[] = [];
    renderAt(
      "/apps/svc_web",
      api(
        {
          getServicePlacement: (req) => ({ ...placement(req), placement: { replicas: 1, selector: "region:eu" } }),
          scaleService: (req) => {
            asked.push(req);
            return {};
          },
        },
        hz1,
        hz2,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    expect(await within(panel).findByRole("textbox", { name: "Servers matching" })).toHaveValue("region:eu");
    expect(within(panel).getByRole("radio", { name: "Matching" })).toBeChecked();
    await userEvent.click(within(panel).getByRole("button", { name: "More replicas" }));
    await userEvent.click(await within(panel).findByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(asked).toHaveLength(1));
    expect(asked[0]?.selector).toBe("region:eu");
    expect(asked[0]?.replicas).toBe(2);
  });

  it("says why it stays where its data is, with nothing to change", async () => {
    renderAt(
      "/apps/svc_web",
      api(
        {
          getServicePlacement: () => ({
            ...placement({} as GetServicePlacementRequest),
            pinnedBecause: "web keeps its data in the volume data on its server, so it stays where it runs",
          }),
        },
        hz1,
        hz2,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    await within(panel).findByText("web keeps its data in the volume data on its server, so it stays where it runs.");
    expect(within(panel).queryByRole("button", { name: "More replicas" })).not.toBeInTheDocument();
  });
});

describe("each server's row (#1049)", () => {
  const coded = (req: GetServicePlacementRequest) => {
    const p = placement(req);
    return {
      ...p,
      servers: p.servers.map((s) =>
        s.serverId === SERVER
          ? { ...s, reasonCode: "runs_already" }
          : s.serverId === "srv_3"
            ? { ...s, reasonCode: "cordoned" }
            : { ...s, reasonCode: "may_take" },
      ),
    };
  };

  it("picks a server by its whole name, with Open beside it (G9)", async () => {
    const user = userEvent.setup();
    renderAt("/apps/svc_web", api({ getServicePlacement: coded }, hz1, hz2, hz3));
    const panel = await screen.findByRole("region", { name: "Replicas" });
    const box = await within(panel).findByRole("checkbox", { name: "hz-2" });
    await user.click(within(panel).getByText("hz-2"));
    expect(box).toBeChecked();
    expect(within(panel).getByRole("link", { name: "Open hz-2" })).toHaveAttribute("href", "/servers/srv_2");
  });

  it("says the scheduler's reasons in zh-CN, from their codes (H1)", async () => {
    await activateLocale("zh-CN");
    try {
      renderAt("/apps/svc_web", api({ getServicePlacement: coded }, hz1, hz2, hz3));
      const panel = await screen.findByRole("region", { name: "副本" });
      expect(await within(panel).findByText("已运行一个副本")).toBeVisible();
      expect(within(panel).getByText("可以运行一个副本")).toBeVisible();
      expect(within(panel).queryByText(/runs a replica already|may take one/)).toBeNull();
    } finally {
      await activateLocale("en");
    }
  });

  it("says a server is away from a database only its own server reaches, from its codes (ADR 0134)", async () => {
    const away = (req: GetServicePlacementRequest) => {
      const p = placement(req);
      return {
        ...p,
        servers: p.servers.map((s) =>
          s.serverId === SERVER
            ? { ...s, reasonCode: "runs_already" }
            : s.serverId === "srv_3"
              ? { ...s, reasonCode: "beside_unknown", reasonArgs: ["shared-db", "hz-1"] }
              : { ...s, reasonCode: "beside", reasonArgs: ["shared-db", "MySQL"] },
        ),
      };
    };
    renderAt("/apps/svc_web", api({ getServicePlacement: away }, hz1, hz2, hz3));
    const panel = await screen.findByRole("region", { name: "Replicas" });
    expect(
      await within(panel).findByText(
        "away from shared-db, a MySQL in another environment, which only its own server reaches",
      ),
    ).toBeVisible();
    expect(within(panel).getByText("away from shared-db, whose address hz-1 hasn't reported yet")).toBeVisible();
    cleanup();
    await activateLocale("zh-CN");
    try {
      renderAt("/apps/svc_web", api({ getServicePlacement: away }, hz1, hz2, hz3));
      const zh = await screen.findByRole("region", { name: "副本" });
      expect(
        await within(zh).findByText(
          "与 shared-db 不在同一台服务器上，它是另一个环境中的 MySQL，只有它自己的服务器能访问",
        ),
      ).toBeVisible();
      expect(within(zh).getByText("与 shared-db 不在同一台服务器上，且 hz-1 尚未报告它的地址")).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });

  it("sets server names in monospace code inside the rebalance row and separates field/rebalance rows (F20)", async () => {
    const longSource = "ip-198-51-100-42.eu-central-1.compute.internal";
    const longDest = "ip-203-0-113-88.ap-northeast-1.compute.internal";
    renderAt(
      "/apps/svc_web",
      api(
        {
          getServicePlacement: (req) => ({
            ...placement(req),
            canReschedule: true,
            rebalanceServers: [longSource, longDest],
          }),
        },
        hz1,
        hz2,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    expect(await within(panel).findByRole("button", { name: "Review recovery policy" })).toBeVisible();
    expect(panel.querySelector(".loss-policy-controls")).not.toBeNull();
    const rebalance = panel.querySelector(".loss-policy-rebalance") as HTMLElement;
    expect(rebalance).not.toBeNull();
    expect(within(rebalance).getByText(longSource, { selector: "code" })).toBeVisible();
    expect(within(rebalance).getByText(longDest, { selector: "code" })).toBeVisible();
    expect(within(rebalance).getByRole("button", { name: "Rebalance" })).toBeVisible();
  });

  it("offers Try again when reading placement fails and marks only ineligible rows as ineligible", async () => {
    const user = userEvent.setup();
    let shouldFail = true;
    renderAt(
      "/apps/svc_web",
      api(
        {
          getServicePlacement: (req) => {
            if (shouldFail) throw new ConnectError("scheduler busy", Code.Unavailable);
            return coded(req);
          },
        },
        hz1,
        hz2,
        hz3,
      ),
    );
    const panel = await screen.findByRole("region", { name: "Replicas" });
    const alert = await within(panel).findByRole("alert");
    expect(alert).toHaveTextContent("Couldn't read where it runs");
    expect(alert).toHaveTextContent("It still runs as it did.");
    shouldFail = false;
    await user.click(within(alert).getByRole("button", { name: "Try again" }));
    expect(await within(panel).findByText("hz-2")).toBeVisible();
    const hz2Row = within(panel).getByText("hz-2").closest("li");
    const hz3Row = within(panel).getByText("hz-3").closest("li");
    expect(hz2Row).toHaveClass("is-idle");
    expect(hz2Row).not.toHaveClass("is-ineligible");
    expect(hz3Row).toHaveClass("is-idle");
    expect(hz3Row).toHaveClass("is-ineligible");
  });
});

function fail(): never {
  throw new Error("with one server, nothing asks where the app runs");
}
