// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { EntrySchema, InputType, ServerInventorySchema, type WatchServersResponse } from "@dockwell/api";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { type Api, feed, onPhone, quietWatch, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

// An app its catalog says runs on amd64 alone (ADR 0102).
const amdOnly = create(EntrySchema, {
  id: "amd-app",
  name: "Amd App",
  summary: "Self-hosted note taking",
  category: "productivity",
  version: "1.0.0",
  appLicense: "MIT",
  architectures: ["amd64"],
  inputs: [{ name: "PASSWORD", label: "Password", type: InputType.SECRET, generate: 32 }],
});

// An app that leaves architectures empty, so it runs on both amd64 and arm64.
const bothArchs = create(EntrySchema, {
  id: "both-app",
  name: "Both App",
  summary: "Runs anywhere in the fleet",
  category: "productivity",
  version: "2.0.0",
  appLicense: "MIT",
  inputs: [{ name: "PASSWORD", label: "Password", type: InputType.SECRET, generate: 32 }],
});

function catalogApi(): Api["catalog"] {
  return {
    listCatalogEntries: () => ({ entries: [amdOnly, bothArchs] }),
    getCatalogEntry: (req) => {
      const entry = req.id === bothArchs.id ? bothArchs : amdOnly;
      return { entry, project: entry.id, values: {}, parts: [] };
    },
  };
}

function withServers(...servers: { id: string; name: string; architecture: string }[]): Api {
  const watch = feed<WatchServersResponse>();
  watch.push(
    ...servers.map((s) =>
      changed(
        aServer({
          id: s.id,
          name: s.name,
          inventory: create(ServerInventorySchema, { osName: "Ubuntu 24.04.1 LTS", architecture: s.architecture }),
        }),
      ),
    ),
    snapshotComplete,
  );
  return {
    servers: { watchServers: watch.stream },
    catalog: catalogApi(),
  };
}

describe("An app that runs on one architecture", () => {
  it("can be put only on a server of it, and says why another can't be chosen", async () => {
    const { container } = renderAt(
      "/catalog/amd-app/install",
      withServers(
        { id: "srv_1", name: "hz-1", architecture: "amd64" },
        { id: "srv_2", name: "pi-1", architecture: "arm64" },
        { id: "srv_3", name: "edge-2", architecture: "" },
      ),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install Amd App" });
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    // The one server that can take it is chosen at once, in one line (#792).
    expect(await within(runsOn).findByText("the only server that can take it")).toBeVisible();
    await userEvent.setup().click(within(runsOn).getByRole("button", { name: "Change where it runs" }));
    expect(within(runsOn).getByRole("checkbox", { name: /hz-1/ })).toBeEnabled();
    expect(within(runsOn).getByRole("checkbox", { name: /pi-1/ })).toBeDisabled();
    expect(within(runsOn).getByRole("checkbox", { name: /edge-2/ })).toBeDisabled();
    expect(runsOn).toHaveTextContent("pi-1arm64");
    expect(runsOn).toHaveTextContent("edge-2Architecture not known yet");
    expect(runsOn).toHaveTextContent("Runs on amd64 alone.");
    await expectAccessible(container);
  });

  it("says the only server can't take it, and plans nothing", async () => {
    renderAt("/catalog/amd-app/install", withServers({ id: "srv_1", name: "pi-1", architecture: "arm64" }));
    const sheet = await screen.findByRole("dialog", { name: "Install Amd App" });
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    expect(within(runsOn).getByRole("alert")).toHaveTextContent("This app runs on amd64 alone, and pi-1 is arm64.");
    expect(within(sheet).getByRole("button", { name: /Review plan/ })).toBeDisabled();
    // Adding a server is the way on, from here (#771).
    await userEvent.setup().click(within(runsOn).getByRole("button", { name: "Add server" }));
    expect(await screen.findByRole("dialog", { name: "Add a server" })).toBeVisible();
  });

  it("says when no server of a fleet can take it, and plans nothing", async () => {
    renderAt(
      "/catalog/amd-app/install",
      withServers(
        { id: "srv_1", name: "pi-1", architecture: "arm64" },
        { id: "srv_2", name: "pi-2", architecture: "arm64" },
      ),
    );
    const sheet = await screen.findByRole("dialog", { name: "Install Amd App" });
    const runsOn = await within(sheet).findByRole("group", { name: "Runs on" });
    expect(within(runsOn).getByRole("checkbox", { name: /pi-1/ })).toBeDisabled();
    expect(within(runsOn).getByRole("checkbox", { name: /pi-2/ })).toBeDisabled();
    expect(within(runsOn).getByRole("alert")).toHaveTextContent(
      "Runs on amd64 alone, and none of your servers is amd64.",
    );
    expect(within(sheet).getByRole("button", { name: /Review plan/ })).toBeDisabled();
    await userEvent.setup().click(within(runsOn).getByRole("button", { name: "Add server" }));
    expect(await screen.findByRole("dialog", { name: "Add a server" })).toBeVisible();
  });
});

describe("Architecture awareness in the catalog", () => {
  it("leaves cards unmarked for apps that run on both, and shows both architectures on the app page", async () => {
    const { container } = renderAt("/catalog", withServers({ id: "srv_1", name: "pi-1", architecture: "arm64" }));
    const bothCard = await screen.findByRole("link", { name: /^Both App/ });
    expect(bothCard.querySelector(".catalog-card-arch")).toBeNull();
    expect(within(bothCard).queryByText(/amd64|arm64/)).not.toBeInTheDocument();

    await userEvent.setup().click(bothCard);
    await screen.findByRole("heading", { level: 1, name: "Both App" });
    const facts = container.querySelector("dl.catalog-facts") as HTMLElement;
    expect(facts).toHaveTextContent("Runs onamd64 and arm64");
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    await expectAccessible(container);
  });

  it("leaves a limited app's card unmarked when every server fits, and shows the plain Runs on fact", async () => {
    const { container } = renderAt(
      "/catalog",
      withServers(
        { id: "srv_1", name: "hz-1", architecture: "amd64" },
        { id: "srv_2", name: "hz-2", architecture: "amd64" },
      ),
    );
    const card = await screen.findByRole("link", { name: /^Amd App/ });
    expect(card.querySelector(".catalog-card-arch")).toBeNull();

    await userEvent.setup().click(card);
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    const facts = container.querySelector("dl.catalog-facts") as HTMLElement;
    expect(facts).toHaveTextContent("Runs onamd64 alone");
    expect(facts.querySelector(".catalog-fact-note")).toBeNull();
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    await expectAccessible(container);
  });

  it("marks a limited app quietly when only some servers fit, and names unfit servers on the app page", async () => {
    const { container } = renderAt(
      "/catalog",
      withServers(
        { id: "srv_1", name: "hz-1", architecture: "amd64" },
        { id: "srv_2", name: "pi-1", architecture: "arm64" },
      ),
    );
    const card = await screen.findByRole("link", { name: /^Amd App/ });
    const mark = card.querySelector(".catalog-card-arch");
    expect(mark).not.toBeNull();
    expect(mark).not.toHaveClass("is-unfit");
    expect(within(card).getByText("Runs on amd64 alone")).toBeVisible();
    expect(within(card).queryByText(/No amd64 server/)).not.toBeInTheDocument();

    await userEvent.setup().click(card);
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    const facts = container.querySelector("dl.catalog-facts") as HTMLElement;
    expect(facts).toHaveTextContent("Runs onamd64 alone Not on pi-1");
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Install Amd App" })).toBeVisible();
    await expectAccessible(container);
  });

  it("summarises unfit servers quietly on the app page when more than two can't run it", async () => {
    const { container } = renderAt(
      "/catalog/amd-app",
      withServers(
        { id: "srv_1", name: "hz-1", architecture: "amd64" },
        { id: "srv_2", name: "pi-1", architecture: "arm64" },
        { id: "srv_3", name: "pi-2", architecture: "arm64" },
        { id: "srv_4", name: "pi-3", architecture: "arm64" },
      ),
    );
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    const facts = container.querySelector("dl.catalog-facts") as HTMLElement;
    expect(facts).toHaveTextContent("Runs onamd64 alone Not on 3 of your servers");
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("warns on the card and near the top of the app page when the only server can't run it, keeping Install reachable", async () => {
    const user = userEvent.setup();
    const { container } = renderAt("/catalog", withServers({ id: "srv_1", name: "pi-1", architecture: "arm64" }));
    const card = await screen.findByRole("link", { name: /^Amd App/ });
    const mark = card.querySelector(".catalog-card-arch");
    expect(mark).toHaveClass("is-unfit");
    expect(within(card).getByText("No amd64 server")).toBeVisible();
    await expectAccessible(container);

    await user.click(card);
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    const notice = screen.getByRole("status");
    expect(notice).toHaveTextContent("Can't run on pi-1");
    expect(notice).toHaveTextContent("Runs on amd64 alone, and pi-1 is arm64.");
    const facts = container.querySelector("dl.catalog-facts") as HTMLElement;
    expect(facts).toHaveTextContent("Runs onamd64 alone");
    expect(facts.querySelector(".catalog-fact-note")).toBeNull();
    await expectAccessible(container);

    // Install stays reachable and opens the install form.
    await user.click(screen.getByRole("link", { name: "Install Amd App" }));
    expect(await screen.findByRole("dialog", { name: "Install Amd App" })).toBeVisible();
  });

  it("warns on the app page when no server in a fleet fits, including on a phone", async () => {
    onPhone();
    const { container } = renderAt(
      "/catalog/amd-app",
      withServers(
        { id: "srv_1", name: "pi-1", architecture: "arm64" },
        { id: "srv_2", name: "pi-2", architecture: "arm64" },
      ),
    );
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    const notice = screen.getByRole("status");
    expect(notice).toHaveTextContent("Can't run on your servers");
    expect(notice).toHaveTextContent("Runs on amd64 alone, and your servers are arm64.");
    expect(screen.getByRole("link", { name: "Install Amd App" })).toBeVisible();
    await expectAccessible(container);
  });

  it("claims nothing about the fleet while a server hasn't reported its architecture", async () => {
    const { container } = renderAt("/catalog", withServers({ id: "srv_1", name: "edge-1", architecture: "" }));
    const card = await screen.findByRole("link", { name: /^Amd App/ });
    expect(card.querySelector(".catalog-card-arch")).toBeNull();

    await userEvent.setup().click(card);
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    const facts = container.querySelector("dl.catalog-facts") as HTMLElement;
    expect(facts).toHaveTextContent("Runs onamd64 alone");
    expect(facts.querySelector(".catalog-fact-note")).toBeNull();
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("does not claim no server fits when one server is unfit and another hasn't reported yet", async () => {
    const { container } = renderAt(
      "/catalog",
      withServers(
        { id: "srv_1", name: "pi-1", architecture: "arm64" },
        { id: "srv_2", name: "edge-1", architecture: "" },
      ),
    );
    const card = await screen.findByRole("link", { name: /^Amd App/ });
    const mark = card.querySelector(".catalog-card-arch");
    expect(mark).not.toBeNull();
    expect(mark).not.toHaveClass("is-unfit");
    expect(within(card).getByText("Runs on amd64 alone")).toBeVisible();

    await userEvent.setup().click(card);
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    const facts = container.querySelector("dl.catalog-facts") as HTMLElement;
    expect(facts).toHaveTextContent("Runs onamd64 alone Not on pi-1");
  });

  it("claims nothing while servers are loading, failed to load, or empty, while still showing Runs on", async () => {
    // Loading (watch stays open without snapshotComplete).
    const loading = renderAt("/catalog", { servers: { watchServers: quietWatch }, catalog: catalogApi() });
    const loadingCard = await screen.findByRole("link", { name: /^Amd App/ });
    expect(loadingCard.querySelector(".catalog-card-arch")).toBeNull();
    await userEvent.setup().click(loadingCard);
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    expect(loading.container.querySelector("dl.catalog-facts")).toHaveTextContent("Runs onamd64 alone");
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    loading.unmount();

    // Failed to load.
    const failed = renderAt("/catalog/amd-app", {
      servers: {
        // biome-ignore lint/correctness/useYield: stream fails before yielding any message
        async *watchServers() {
          throw new ConnectError("unavailable", Code.Unavailable);
        },
      },
      catalog: catalogApi(),
    });
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    expect(failed.container.querySelector("dl.catalog-facts")).toHaveTextContent("Runs onamd64 alone");
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    failed.unmount();

    // Empty fleet.
    const empty = renderAt("/catalog", withServers());
    const emptyCard = await screen.findByRole("link", { name: /^Amd App/ });
    expect(emptyCard.querySelector(".catalog-card-arch")).toBeNull();
    await userEvent.setup().click(emptyCard);
    await screen.findByRole("heading", { level: 1, name: "Amd App" });
    expect(empty.container.querySelector("dl.catalog-facts")).toHaveTextContent("Runs onamd64 alone");
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });
});
