// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  Connection,
  ControlPlaneSchema,
  GetControlPlaneResponseSchema,
  PanelServedBy,
  ServiceManager,
  StateStoreEngine,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { authState } from "../../test/auth";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { INSTALL_COMMAND } from "./ControlPlanePage";

const MiB = 1024 * 1024;

type Plane = MessageInitShape<typeof ControlPlaneSchema>;

function plane(init: Plane = {}) {
  return create(GetControlPlaneResponseSchema, {
    controlPlane: create(ControlPlaneSchema, {
      build: { version: "v0.4.0", commit: "3f2a9c1d4e5b6a7b", commitTime: timestampFromDate(new Date(2026, 10, 3)) },
      startTime: timestampFromDate(new Date(Date.now() - 3 * 86_400_000)),
      dataDir: "/var/lib/dockwell",
      keyFile: "/var/lib/dockwell/control/key",
      store: {
        engine: StateStoreEngine.SQLITE,
        location: "/var/lib/dockwell/control/state.db",
        version: "3.50.4",
        sizeBytes: BigInt(14 * MiB),
        roundTrip: { nanos: 400_000 },
      },
      panel: { listen: "127.0.0.1:7600", servedBy: PanelServedBy.NONE },
      agents: { listen: ":7443", url: "https://192.0.2.10:7443", publicUrls: ["https://203.0.113.7:7443"] },
      memoryBytes: BigInt(96 * MiB),
      serviceManager: ServiceManager.SYSTEMD,
      ...init,
    } as Plane),
  });
}

const control = aServer({ id: "srv_1", name: "hz-1", controlServer: true, agentBuild: { version: "v0.4.0" } });
// Joined, its agent never connected: joining gave it a last-seen time all the same.
const waiting = aServer({
  id: "srv_4",
  name: "hz-4",
  connection: Connection.PENDING,
  lastSeenTime: timestampFromDate(new Date(Date.now() - 22 * 60_000)),
});
const away = aServer({
  id: "srv_2",
  name: "hz-2",
  connection: Connection.UNREACHABLE,
  agentBuild: { version: "v0.4.0" },
  lastSeenTime: timestampFromDate(new Date(Date.now() - 12 * 60_000)),
});
const behind = aServer({ id: "srv_3", name: "pi-1", agentBuild: { version: "v0.3.2" } });

function renderPlane(init: Plane = {}, more: Api = {}, servers = [control]) {
  const watch = feed<WatchServersResponse>();
  watch.push(...servers.map(changed), snapshotComplete);
  return renderAt("/settings/control-plane", {
    servers: { watchServers: watch.stream },
    settings: { getControlPlane: () => plane(init) },
    ...more,
  });
}

/** A panel by its title, once what it says has come. */
async function panel(name: string): Promise<HTMLElement> {
  await waitFor(() => expect(screen.getByRole("region", { name }).querySelector("[aria-busy=true]")).toBeNull());
  return screen.getByRole("region", { name });
}

/** Opens a panel's "by hand" disclosure, where its commands are. */
describe("Control plane", () => {
  it("says what runs it, where it keeps its state, and how it's doing", async () => {
    const { container } = renderPlane();
    expect(await screen.findByRole("heading", { level: 1, name: "Control plane" })).toBeVisible();
    expect(
      within(screen.getByRole("navigation", { name: "Settings" })).getByRole("link", { name: "Control plane" }),
    ).toHaveAttribute("aria-current", "page");
    expect(await screen.findByText("Panel, API and scheduler for this install · one replica, on hz-1")).toBeVisible();

    const replica = await screen.findByRole("article", { name: "hz-1" });
    await waitFor(() => expect(replica).not.toHaveAttribute("aria-busy", "true"));
    expect(within(replica).getByText("Healthy")).toBeVisible();
    expect(within(replica).getByRole("link", { name: "hz-1" })).toHaveAttribute("href", "/servers/srv_1");
    expect(within(replica).getByText("SQLite, on this server")).toBeVisible();
    expect(within(replica).getByText("0.4.0")).toHaveAttribute("title", "v0.4.0");
    expect(within(replica).getByText("96 MB with its agent, of a 250 MB budget")).toBeVisible();

    const store = await panel("State store");
    expect(within(store).getByText("SQLite 3.50.4")).toBeVisible();
    expect(within(store).getByText("/var/lib/dockwell/control/state.db")).toBeVisible();
    expect(within(store).getByText("14 MB")).toBeVisible();
    expect(within(store).getByText("0.4 ms")).toBeVisible();
    expect(within(store).getByText("/var/lib/dockwell/control/key")).toBeVisible();

    const addresses = await panel("Addresses");
    expect(within(addresses).getByText("127.0.0.1:7600")).toBeVisible();
    expect(within(addresses).getByText(":7443")).toBeVisible();
    expect(within(addresses).getByText("https://192.0.2.10:7443")).toBeVisible();
    expect(within(addresses).getByText("https://203.0.113.7:7443")).toBeVisible();
    await expectAccessible(container);
  });

  it("names the install it serves, once it has a name", async () => {
    renderPlane({}, { auth: { getAuthState: () => authState({ installName: "Acme servers" }) } });
    expect(await screen.findByText("Panel, API and scheduler for Acme servers · one replica, on hz-1")).toBeVisible();
  });

  it("says how the control plane's own backup stands, with its actions, never a command to copy by hand (#1206 audit, D1)", async () => {
    const user = userEvent.setup();
    let taken = 0;
    renderPlane(
      {},
      {
        controlBackup: {
          getControlBackup: () => ({ install: "ins_1" }),
          takeControlBackup: () => {
            taken++;
            return {};
          },
        },
      },
    );
    const backups = await panel("Backups");
    await waitFor(() => expect(backups).toHaveTextContent("Newest off-site copyNo destination"));
    expect(backups).not.toHaveTextContent("doesn't back itself up");
    expect(backups).not.toHaveTextContent(/tar |systemctl|By hand/);
    expect(within(backups).queryByRole("button", { name: /Copy/ })).toBeNull();
    expect(within(backups).getByRole("link", { name: "Control plane backups" })).toHaveAttribute(
      "href",
      "/settings/backups",
    );
    expect(within(backups).getByRole("link", { name: "Apps' backups" })).toHaveAttribute("href", "/backups");
    await user.click(within(backups).getByRole("button", { name: "Take one now" }));
    await waitFor(() => expect(taken).toBe(1));
    await user.click(within(backups).getByRole("button", { name: "Pick a destination" }));
    expect(await screen.findByRole("dialog")).toBeVisible();
  });

  it("says each state of the control plane's own backup with its action: none yet, failed, taking one (the review's L8)", async () => {
    const answers = [
      { install: "ins_1", offsite: { name: "Offsite" } },
      { install: "ins_1", offsite: { name: "Offsite" }, problem: "The destination refused the upload." },
      { install: "ins_1", offsite: { name: "Offsite" }, running: true },
      { install: "ins_1", offsite: { name: "Offsite" }, requested: true },
    ];
    for (const [i, answer] of answers.entries()) {
      const { unmount } = renderPlane({}, { controlBackup: { getControlBackup: () => answer } });
      // Not panel(), which waits for nothing busy: a backup under way keeps its button busy.
      const backups = await screen.findByRole("region", { name: "Backups" });
      await waitFor(() => expect(backups).toHaveTextContent("Newest off-site copy"));
      const take = within(backups).getByRole("button", { name: "Take one now" });
      // A destination: it says Change, not Pick.
      expect(within(backups).getByRole("button", { name: "Change destination" })).toBeVisible();
      if (i === 0) {
        expect(backups).toHaveTextContent("None yet");
        expect(take).toBeEnabled();
      }
      if (i === 1) expect(within(backups).getByText("The last backup failed")).toBeVisible();
      if (i === 2) {
        expect(within(backups).getByRole("status")).toHaveTextContent("Taking a backup");
        expect(take).toHaveAttribute("aria-busy", "true");
      }
      if (i === 3) {
        expect(within(backups).getByRole("status")).toHaveTextContent("Backup queued");
        expect(take).toBeDisabled();
      }
      unmount();
    }
  });

  it("names a Postgres store, which the control plane's backups take as they take SQLite", async () => {
    renderPlane({
      store: {
        engine: StateStoreEngine.POSTGRES,
        location: "postgres://dockwell@db.example.com:5432/dockwell",
        version: "17.2",
        sizeBytes: BigInt(40 * MiB),
        roundTrip: { nanos: 30_000 },
      },
    });
    const store = await panel("State store");
    expect(within(store).getByText("PostgreSQL 17.2")).toBeVisible();
    expect(within(store).getByText("under 0.1 ms")).toBeVisible();
    expect(within(store).getByText("Ready for more than one control plane")).toBeVisible();
    expect(screen.queryByText(/pg_dump/)).toBeNull();
    expect(within(screen.getByRole("article", { name: "hz-1" })).getByText("PostgreSQL")).toBeVisible();
  });

  it("shows how to upgrade as a command with Copy, and claims nothing of releases it hasn't checked (#801)", async () => {
    renderPlane();
    const updates = await panel("Updates");
    expect(within(updates).getByText("0.4.0 runs here")).toBeVisible();
    expect(within(updates).getByText("Built 3 Nov from 3f2a9c1d4e5b")).toBeVisible();
    expect(within(updates).getByText(INSTALL_COMMAND)).toBeVisible();
    expect(within(updates).getByRole("button", { name: /Copy/ })).toBeVisible();
    expect(within(updates).getByText("Over SSH, to update to the newest release")).toBeVisible();
    expect(INSTALL_COMMAND).toBe(
      "curl -fsSL https://raw.githubusercontent.com/Dockwell/dockwell/main/scripts/install.sh | sudo sh",
    );
    expect(within(updates).queryByText(/current|latest/i)).toBeNull();
  });

  it("says an agent that joined and never connected hasn't, whatever its join's time", async () => {
    renderPlane({}, {}, [control, waiting]);
    const agents = await panel("Agents");
    expect(within(agents).getByText("hasn't connected yet")).toBeVisible();
    expect(agents).not.toHaveTextContent("last heard");
  });

  it("counts its agents, and names those away or on another version", async () => {
    renderPlane({}, {}, [control, away, behind]);
    const agents = await panel("Agents");
    expect(within(agents).getByText("3")).toBeVisible();
    expect(within(agents).getByText("agents · 2 on 0.4.0, 1 on another version")).toBeVisible();
    expect(within(agents).getByText("2 connected")).toBeVisible();
    expect(within(agents).getByText("hz-2")).toBeVisible();
    expect(within(agents).getByText("not connected, last heard 12 min ago")).toBeVisible();
    expect(within(agents).getByText("pi-1")).toBeVisible();
    expect(within(agents).getByText("runs 0.3.2")).toBeVisible();
    // Its Updates tab has the command that updates it, so the way there is a link, not a sentence.
    expect(within(agents).getByRole("link", { name: "Update the agent on pi-1" })).toHaveAttribute(
      "href",
      "/servers/srv_3/updates",
    );
    expect(agents).not.toHaveTextContent("run the install script again");
    expect(within(agents).getByRole("link", { name: "Servers" })).toHaveAttribute("href", "/servers");
  });

  it("adds a server from the foot of Agents, as another agent joins", async () => {
    const user = userEvent.setup();
    renderPlane({}, {}, [control]);
    const agents = await panel("Agents");
    await user.click(within(agents).getByRole("button", { name: "Add server" }));
    expect(await screen.findByRole("dialog", { name: "Add a server" })).toBeVisible();
  });

  it("says when it can't say how the control plane is, and tries again", async () => {
    const user = userEvent.setup();
    let fail = true;
    renderAt("/settings/control-plane", {
      settings: {
        getControlPlane: () => {
          if (fail) throw new ConnectError("the state store at state.db doesn't answer", Code.Unavailable);
          return plane();
        },
      },
    });
    expect(await screen.findByText("Dockwell can't say how its control plane is")).toBeVisible();
    fail = false;
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("SQLite 3.50.4")).toBeVisible();
    expect(screen.queryByText("Dockwell can't say how its control plane is")).toBeNull();
  });

  it("is a section of Settings on a phone, which leads back to the list", async () => {
    onPhone();
    renderPlane();
    expect(await screen.findByRole("heading", { level: 1, name: "Control plane" })).toBeVisible();
    const back = screen.getByRole("link", { name: "Back" });
    expect(back).toHaveAttribute("href", "/settings");
    // Settings is above this page, not this page.
    expect(back).not.toHaveAttribute("aria-current");
    expect(screen.queryByRole("navigation", { name: "Settings" })).toBeNull();
  });
});
