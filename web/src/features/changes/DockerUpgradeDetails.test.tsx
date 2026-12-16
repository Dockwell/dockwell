// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { ChangeSchema, ChangeState, StepState, type WatchChangeResponse } from "@dockwell/api";
import { screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { feed, renderAt } from "../../test/render";

it("links the failed container to its service in the right environment", async () => {
  const resource = { kind: "server.host", scope: "srv_a", name: "host" };
  const step = { serverId: "srv_a", resourceId: "host_a", resource };
  const failedService = { kind: "service", scope: "env_prod", name: "worker" };
  const problem = "worker-1 is restarting and should be running. Check the container logs";
  const change = create(ChangeSchema, {
    id: "chg_docker",
    summary: "Upgrade Docker",
    state: ChangeState.FAILED,
    plan: {
      waveRules: 1,
      resources: [{ id: "host_a", resource, dockerUpgrade: { to: "27.5.1" } }],
      servers: [{ serverId: "srv_a", serverName: "alpha", steps: [{ ...step, dockerUpgrade: { to: "27.5.1" } }] }],
    },
    steps: [{ ...step, state: StepState.FAILED, dockerUpgrade: { phase: "released", problem, failedService } }],
  });
  renderAt("/changes/chg_docker", {
    changes: { getChange: () => ({ change }), watchChange: feed<WatchChangeResponse>().stream },
    services: {
      listServices: () => ({
        services: [
          { id: "svc_dev", resource: { ...failedService, scope: "env_dev" } },
          { id: "svc_prod", resource: failedService },
        ],
      }),
    },
  });
  expect(await screen.findByText(problem)).toBeInTheDocument();
  expect(await screen.findByRole("link", { name: "worker" })).toHaveAttribute("href", "/apps/svc_prod");
});
