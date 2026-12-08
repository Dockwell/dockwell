// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ChangeSchema,
  ChangeState,
  Connection,
  type GetServerMeshResponseSchema,
  PlanAction,
  Role,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { authState, mira } from "../../test/auth";
import { type Api, feed, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

afterEach(() => {
  vi.useRealTimers();
});

const NOW = new Date(2026, 10, 4, 12, 0);

const meshPlan = {
  summary: { change: 1 },
  resources: [{ id: "mesh_fleet", resource: { kind: "fleet.mesh", name: "mesh" }, action: PlanAction.UPDATE }],
};

function renderPanel(
  server: ReturnType<typeof aServer>,
  fleet: ReturnType<typeof aServer>[],
  mesh: MessageInitShape<typeof GetServerMeshResponseSchema> | (() => never),
  extra: Api = {},
) {
  const watch = feed<WatchServersResponse>();
  watch.push(...fleet.map(changed), snapshotComplete);
  return renderAt(`/servers/${server.id}`, {
    ...extra,
    servers: {
      watchServers: watch.stream,
      getServerMesh: typeof mesh === "function" ? mesh : () => mesh,
      ...extra.servers,
    },
  });
}

describe("ServerMeshPanel (E3)", () => {
  const web1 = aServer({ id: "srv_1", name: "web-1", connection: Connection.CONNECTED });
  const web2 = aServer({ id: "srv_2", name: "web-2", connection: Connection.CONNECTED });
  const web3 = aServer({ id: "srv_3", name: "web-3", connection: Connection.CONNECTED });

  it("shows this server's healthy private network facts, relay role, and peers", async () => {
    const user = userEvent.setup();
    let rotated = "";
    const change = create(ChangeSchema, { id: "chg_rot", state: ChangeState.PLANNED, plan: meshPlan });
    renderPanel(
      web1,
      [web1, web2],
      {
        relayServerId: "srv_1",
        servers: [
          {
            serverId: "srv_1",
            name: "web-1",
            address: "10.111.255.1",
            containerBlock: "10.112.0.0/20",
            endpoint: "192.0.2.10:51820",
            state: "running",
            canRotateKey: true,
            peers: [
              {
                serverId: "srv_2",
                name: "web-2",
                running: true,
                path: "public_ipv4",
                receivedBytes: 2048n,
                sentBytes: 4096n,
                lastHandshake: timestampFromDate(new Date(NOW.getTime() - 20_000)),
              },
            ],
          },
          {
            serverId: "srv_2",
            name: "web-2",
            address: "10.111.255.2",
            containerBlock: "10.112.16.0/20",
            endpoint: "192.0.2.20:51820",
            state: "running",
            peers: [{ serverId: "srv_1", name: "web-1", running: true, path: "public_ipv4" }],
          },
        ],
      },
      {
        changes: {
          planServerMesh: (req) => {
            rotated = req.rotateServerId;
            return { change };
          },
        },
      },
    );

    const card = await screen.findByRole("region", { name: "Private network" });
    await within(card).findByText("10.111.255.1");
    expect(within(card).getByText("10.112.0.0/20")).toBeVisible();
    expect(within(card).getByText("192.0.2.10:51820")).toBeVisible();
    expect(within(card).getByText("Relay")).toBeVisible();
    expect(within(card).getAllByText("Running").length).toBeGreaterThanOrEqual(2);

    // Lists each peer by name without repeating web-1 on every row, and opens facts with a link to the peer.
    const peerToggle = within(card).getByRole("button", { name: "web-2" });
    await user.click(peerToggle);
    expect(within(card).getByRole("link", { name: "web-2" })).toHaveAttribute("href", "/servers/srv_2");

    await user.click(within(card).getByRole("button", { name: "Rotate WireGuard key" }));
    expect(rotated).toBe("srv_1");
  });

  it("shows a peer on a fallback with its history, hold-back reason, and Switch to action", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: NOW });
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    let switchedTo = "";
    const change = create(ChangeSchema, { id: "chg_sw", state: ChangeState.PLANNED, plan: meshPlan });
    const peer = {
      serverId: "srv_2",
      name: "web-2",
      running: true,
      path: "tailscale",
      previousPath: "public_ipv4",
      switchReason: "active_path_failed",
      switchedAt: timestampFromDate(new Date(NOW.getTime() - 14 * 60_000)),
      pathSwitch: { firstServerId: "srv_1", secondServerId: "srv_2", kind: "public_ipv4" },
      switchReviewReason: { code: "recovery_rejected" },
      switchRetryAt: timestampFromDate(new Date(NOW.getTime() + 8 * 60_000)),
    };
    renderPanel(
      web1,
      [web1, web2],
      {
        servers: [
          {
            serverId: "srv_1",
            name: "web-1",
            address: "10.111.255.1",
            state: "running",
            peers: [peer],
          },
          {
            serverId: "srv_2",
            name: "web-2",
            address: "10.111.255.2",
            state: "running",
            peers: [{ ...peer, serverId: "srv_1", name: "web-1" }],
          },
        ],
      },
      {
        changes: {
          planServerMesh: (req) => {
            switchedTo = req.pathSwitch?.kind ?? "";
            return { change };
          },
        },
      },
    );

    const card = await screen.findByRole("region", { name: "Private network" });
    await within(card).findByText("1 pair on a fallback");
    expect(within(card).getByText("On a fallback")).toBeVisible();
    expect(card).toHaveTextContent(/Public IPv4 stopped answering 14 min ago/);
    expect(card).toHaveTextContent(/Public IPv4 failed its last proof\. Dockwell tries again in [78] min\./);

    await user.click(within(card).getByRole("button", { name: "Switch to Public IPv4" }));
    expect(switchedTo).toBe("public_ipv4");
  });

  it("uses the shared Down state and fix when a peer is down, and doesn't repeat fixes when this server is down", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: NOW });
    const downPeer = aServer({
      id: "srv_2",
      name: "web-2",
      connection: Connection.UNREACHABLE,
      lastSeenTime: timestampFromDate(new Date(NOW.getTime() - 5 * 60_000)),
    });
    const { unmount } = renderPanel(web1, [web1, downPeer], {
      servers: [
        {
          serverId: "srv_1",
          name: "web-1",
          address: "10.111.255.1",
          state: "running",
          peers: [{ serverId: "srv_2", name: "web-2", running: false, path: "public_ipv4" }],
        },
        {
          serverId: "srv_2",
          name: "web-2",
          address: "10.111.255.2",
          state: "running",
          peers: [{ serverId: "srv_1", name: "web-1", running: true, path: "public_ipv4" }],
        },
      ],
    });

    const card = await screen.findByRole("region", { name: "Private network" });
    await within(card).findByText("Down");
    expect(within(card).getByText("Last heard 5 min ago")).toBeVisible();
    expect(within(card).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    unmount();

    // When THIS server is down, its header badge shows Down with Last heard, without repeating restart buttons on every peer.
    const downSelf = aServer({
      id: "srv_1",
      name: "web-1",
      connection: Connection.UNREACHABLE,
      lastSeenTime: timestampFromDate(new Date(NOW.getTime() - 3 * 60_000)),
    });
    renderPanel(downSelf, [downSelf, web2, web3], {
      servers: [
        {
          serverId: "srv_1",
          name: "web-1",
          address: "10.111.255.1",
          state: "running",
          peers: [
            { serverId: "srv_2", name: "web-2", running: true, path: "public_ipv4" },
            { serverId: "srv_3", name: "web-3", running: true, path: "public_ipv4" },
          ],
        },
        {
          serverId: "srv_2",
          name: "web-2",
          address: "10.111.255.2",
          state: "running",
          peers: [{ serverId: "srv_1", name: "web-1", running: false, path: "public_ipv4" }],
        },
        {
          serverId: "srv_3",
          name: "web-3",
          address: "10.111.255.3",
          state: "running",
          peers: [{ serverId: "srv_1", name: "web-1", running: false, path: "public_ipv4" }],
        },
      ],
    });

    const downCard = await screen.findByRole("region", { name: "Private network" });
    await within(downCard).findByText("10.111.255.1");
    // H1 & N3: panel summary shows Down + Last heard, Peers explains why rows are muted, and live peer rows do NOT inherit Down or Last heard.
    expect(within(downCard).getAllByText("Down")).toHaveLength(1);
    expect(within(downCard).getAllByText("Last heard 3 min ago")).toHaveLength(1);
    expect(within(downCard).getByText("As last reported before this server went down.")).toBeVisible();
    const peerList = within(downCard).getByRole("list", { name: "Each peer" });
    const web2Row = within(peerList).getByRole("button", { name: "web-2" }).closest("li") as HTMLElement;
    expect(web2Row).toHaveTextContent("web-2");
    expect(web2Row).toHaveTextContent("Public IPv4");
    expect(web2Row).not.toHaveTextContent("Down");
    expect(web2Row).not.toHaveTextContent("Last heard");
    expect(within(downCard).queryByRole("button", { name: "Copy the restart command" })).toBeNull();
  });

  it("still marks a down peer with its own Down state and fix when both this server and the peer are away (H1, L1)", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: NOW });
    const downSelf = aServer({
      id: "srv_1",
      name: "web-1",
      connection: Connection.UNREACHABLE,
      lastSeenTime: timestampFromDate(new Date(NOW.getTime() - 3 * 60_000)),
    });
    const downPeer = aServer({
      id: "srv_2",
      name: "web-2",
      connection: Connection.UNREACHABLE,
      lastSeenTime: timestampFromDate(new Date(NOW.getTime() - 9 * 60_000)),
    });
    renderPanel(downSelf, [downSelf, downPeer, web3], {
      servers: [
        {
          serverId: "srv_1",
          name: "web-1",
          address: "10.111.255.1",
          state: "running",
          peers: [
            { serverId: "srv_2", name: "web-2", running: false, path: "public_ipv4" },
            { serverId: "srv_3", name: "web-3", running: true, path: "public_ipv4" },
          ],
        },
        {
          serverId: "srv_2",
          name: "web-2",
          address: "10.111.255.2",
          state: "running",
          peers: [{ serverId: "srv_1", name: "web-1", running: false, path: "public_ipv4" }],
        },
        {
          serverId: "srv_3",
          name: "web-3",
          address: "10.111.255.3",
          state: "running",
          peers: [{ serverId: "srv_1", name: "web-1", running: false, path: "public_ipv4" }],
        },
      ],
    });

    const card = await screen.findByRole("region", { name: "Private network" });
    await within(card).findByText("10.111.255.1");
    const peerList = within(card).getByRole("list", { name: "Each peer" });
    const web2Row = within(peerList).getByRole("button", { name: "web-2" }).closest("li") as HTMLElement;
    const web3Row = within(peerList).getByRole("button", { name: "web-3" }).closest("li") as HTMLElement;
    // Peer web-2 is itself down: shows its own Down badge, its own Last heard (9 min), and restart fix.
    expect(within(web2Row).getByText("Down")).toBeVisible();
    expect(within(web2Row).getByText("Last heard 9 min ago")).toBeVisible();
    expect(within(web2Row).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    // Peer web-3 is live: does NOT show Down or Last heard.
    expect(web3Row).not.toHaveTextContent("Down");
    expect(web3Row).not.toHaveTextContent("Last heard");
  });

  it("shows Waiting for its agent when this server or a peer has never connected", async () => {
    const waitingPeer = aServer({ id: "srv_2", name: "web-2", connection: Connection.PENDING });
    const { unmount } = renderPanel(web1, [web1, waitingPeer], {
      servers: [
        {
          serverId: "srv_1",
          name: "web-1",
          address: "10.111.255.1",
          state: "running",
          peers: [{ serverId: "srv_2", name: "web-2", running: false, path: "public_ipv4" }],
        },
        {
          serverId: "srv_2",
          name: "web-2",
          address: "10.111.255.2",
          state: "waiting_agent",
        },
      ],
    });

    const card = await screen.findByRole("region", { name: "Private network" });
    await within(card).findByText("Waiting for its agent");
    expect(within(card).getByRole("button", { name: "Copy the start command" })).toBeVisible();
    // F10: a waiting peer never renders an active path label.
    const waitingPeerRow = within(card).getByRole("button", { name: "web-2" }).closest("li") as HTMLElement;
    expect(waitingPeerRow).toHaveAttribute("data-state", "waiting");
    expect(waitingPeerRow.querySelector(".mesh-pair-path")).toBeEmptyDOMElement();
    unmount();

    // F8 & L1: a waiting server itself has nothing reported yet, leaves Copy the start command to the
    // page-top callout (matching a down server), hides empty peer rows / "As last reported.", and
    // offers no primary Review network plan button.
    const waitingSelf = aServer({ id: "srv_1", name: "web-1", connection: Connection.PENDING });
    renderPanel(waitingSelf, [waitingSelf, web2], {
      servers: [
        { serverId: "srv_1", name: "web-1", state: "not_joined" },
        {
          serverId: "srv_2",
          name: "web-2",
          address: "10.111.255.2",
          state: "running",
          peers: [{ serverId: "srv_1", name: "web-1", running: false, problem: "peer offline" }],
        },
      ],
    });
    const waitingCard = await screen.findByRole("region", { name: "Private network" });
    await within(waitingCard).findByText("Waiting for its agent");
    expect(within(waitingCard).getByText("Nothing reported yet. It joins once its agent connects.")).toBeVisible();
    expect(within(waitingCard).queryByRole("button", { name: "Copy the start command" })).toBeNull();
    expect(within(waitingCard).queryByText("As last reported.")).toBeNull();
    expect(within(waitingCard).queryByRole("button", { name: "Review network plan" })).toBeNull();
    expect(within(waitingCard).queryByRole("button", { name: "Set up private network" })).toBeNull();
    expect(within(waitingCard).queryByRole("list", { name: "Each peer" })).toBeNull();
  });

  it("shows Set up private network when the fleet network is off, and hides on a single server or for non-admins", async () => {
    const user = userEvent.setup();
    let planned = false;
    const change = create(ChangeSchema, { id: "chg_setup", state: ChangeState.PLANNED, plan: meshPlan });
    const { unmount } = renderPanel(
      web1,
      [web1, web2],
      {
        servers: [
          { serverId: "srv_1", name: "web-1", state: "not_joined" },
          { serverId: "srv_2", name: "web-2", state: "not_joined" },
        ],
      },
      {
        changes: {
          planServerMesh: () => {
            planned = true;
            return { change };
          },
        },
      },
    );

    const card = await screen.findByRole("region", { name: "Private network" });
    await within(card).findByText("Not in the network yet");
    expect(within(card).getByText(/Containers on different servers can't reach each other/)).toBeVisible();
    await user.click(within(card).getByRole("button", { name: "Set up private network" }));
    expect(planned).toBe(true);
    unmount();

    // Single-server install shows nothing.
    const solo = renderPanel(web1, [web1], { servers: [] });
    await waitFor(() => expect(screen.queryByRole("region", { name: "Private network" })).toBeNull());
    solo.unmount();

    // A viewer without getServerMesh access sees nothing.
    renderPanel(
      web1,
      [web1, web2],
      () => {
        throw new ConnectError("forbidden", Code.PermissionDenied);
      },
      { auth: { getAuthState: () => authState({ user: { ...mira, role: Role.VIEWER } }) } },
    );
    await waitFor(() => expect(screen.queryByRole("region", { name: "Private network" })).toBeNull());
  });
});
