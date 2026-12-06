// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { DeploymentState, ImageBuildSchema, type WatchServersResponse } from "@dockwell/api";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { anApp, aRevision, places, SERVER } from "../../test/apps";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";

const hz1 = aServer({ id: SERVER, name: "hz-1" });
const FULL_TAG = "dockwell.invalid/svc_01m9515sm3s3jd27dspmkjqb4j:ecff3d2d31a6-01m9515sm4wqdm36sxm7jzzjag";
const COMMIT = "ecff3d2d31a60000000000000000000000000000";

function builtApp(
  overrides: { image?: string; url?: string; ref?: string; commit?: string; state?: DeploymentState } = {},
) {
  const service = anApp(
    "order-api",
    overrides.image ?? FULL_TAG,
    {},
    {
      deployments: [{ serverId: SERVER, serverName: "hz-1", state: overrides.state ?? DeploymentState.LIVE }],
    },
  );
  if (service.spec) {
    service.spec.build = create(ImageBuildSchema, {
      source: {
        case: "git",
        value: {
          url: overrides.url ?? "https://github.com/acme/web.git",
          ref: overrides.ref ?? "refs/heads/main",
          commit: overrides.commit ?? COMMIT,
        },
      },
    });
  }
  return service;
}

function api(services: ReturnType<typeof anApp>[], revisions: ReturnType<typeof aRevision>[] = []): Api {
  const watch = feed<WatchServersResponse>();
  watch.push(changed(hz1), snapshotComplete);
  return {
    resources: places(),
    services: { listServices: () => ({ services }), listServiceRevisions: () => ({ revisions }) },
    servers: { watchServers: watch.stream },
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("Built app image display (#1073, I5)", () => {
  it("shows Built from <repo> · <branch> · <short commit> on the Image row from build source data and copies the full tag", async () => {
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText");
    const { container } = renderAt("/apps/svc_order-api", api([builtApp()]));

    const running = await screen.findByRole("region", { name: "What runs" });
    const imageRow = running.querySelector(".app-running-image") as HTMLElement;
    expect(imageRow).toHaveTextContent("ImageBuilt from web · main · ecff3d2");
    expect(imageRow).not.toHaveTextContent("dockwell.invalid/");

    await user.click(within(imageRow).getByRole("button", { name: "Copy the image" }));
    expect(writeText).toHaveBeenCalledWith(FULL_TAG);
    await expectAccessible(container);
  });

  it("uses the build source data rather than parsing the image tag", async () => {
    // Even if the internal image tag carries a different hash, the Image row reads from GitSource.
    const app = builtApp({
      image: "dockwell.invalid/svc_custom:000000000000-01k",
      url: "http://127.0.0.1:42999/web",
      ref: "refs/heads/release",
      commit: "abcdef1234567890abcdef1234567890abcdef12",
    });
    renderAt("/apps/svc_order-api", api([app]));
    const running = await screen.findByRole("region", { name: "What runs" });
    expect(running.querySelector(".app-running-image")).toHaveTextContent("Built from web · release · abcdef1");
  });

  it("uses the previous revision's gitSource while a new build is deploying", async () => {
    const app = builtApp({ state: DeploymentState.PENDING });
    app.revision = 2n;
    const prev = aRevision(1n, FULL_TAG);
    prev.gitSource = {
      $typeName: "dockwell.resource.v1alpha1.GitSource",
      url: "https://github.com/acme/web.git",
      ref: "refs/heads/main",
      commit: "1122334455667788990011223344556677889900",
    };
    renderAt("/apps/svc_order-api", api([app], [aRevision(2n, FULL_TAG), prev]));
    const running = await screen.findByRole("region", { name: "What runs" });
    expect(running.querySelector(".app-running-image")).toHaveTextContent("Built from web · main · 1122334");
  });

  it("shows <repo>@<branch> · <short commit> on the Apps list second line on desktop", async () => {
    const { container } = renderAt("/apps", api([builtApp()]));
    const table = await screen.findByRole("table", { name: "Apps" });
    const row = within(table).getByRole("row", { name: /order-api/ });
    expect(row).toHaveTextContent("web@main · ecff3d2");
    expect(row).not.toHaveTextContent("dockwell.invalid/");
    await expectAccessible(container);
  });

  it("shows <repo>@<branch> · <short commit> on the Apps list second line on a phone", async () => {
    onPhone();
    const { container } = renderAt("/apps", api([builtApp()]));
    const link = await screen.findByRole("link", { name: /order-api/ });
    expect(link).toHaveTextContent("web@main · ecff3d2");
    expect(link).not.toHaveTextContent("dockwell.invalid/");
    await expectAccessible(container);
  });

  it("keeps the short commit in .image-name-end so long repo and branch names truncate first (#1073 L1)", async () => {
    const longApp = builtApp({
      url: "https://github.com/acme/order-service-backend.git",
      ref: "refs/heads/feature/add-order-export-endpoint",
    });
    renderAt("/apps", api([longApp]));
    const table = await screen.findByRole("table", { name: "Apps" });
    const row = within(table).getByRole("row", { name: /order-api/ });
    expect(row.querySelector(".image-name-path")).toHaveTextContent(
      "order-service-backend@feature/add-order-export-endpoint ·",
    );
    expect(row.querySelector(".image-name-end")).toHaveTextContent("ecff3d2");
  });
});
