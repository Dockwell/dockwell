// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  IngressProblem,
  type RequestTrace,
  RequestTraceSchema,
  Role,
  TraceAddressSchema,
  TraceCertificateHolder,
  TraceDnsMode,
  TraceProblem,
  TraceState,
  TraceStepKind,
  TraceUnknownKind,
  TrafficProblem,
} from "@dockwell/api";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { anApp, ENV, places } from "../../test/apps";
import { authState } from "../../test/auth";
import { renderWithApi } from "../../test/render";
import { TraceRequest, TraceSheet } from "./TraceRequest";

/** A trace of shop.example.com through web-1 and web-2, which every row below varies. */
function aTrace(over: MessageInitShape<typeof RequestTraceSchema> = {}): RequestTrace {
  const ingress = (id: string, name: string, state = TraceState.OK, steps = {}) => ({
    serverId: id,
    serverName: name,
    region: "fra",
    addresses: [id === "srv_1" ? "192.0.2.1" : "192.0.2.2"],
    state,
    steps: [
      { kind: TraceStepKind.INGRESS, state: TraceState.OK, ...(steps as object) },
      {
        kind: TraceStepKind.CERTIFICATE,
        state: TraceState.OK,
        certificate: {
          holder: TraceCertificateHolder.FLEET,
          held: true,
          approved: true,
          delivered: true,
          names: ["shop.example.com"],
          notAfter: timestampFromDate(new Date("2027-02-01T00:00:00Z")),
        },
      },
      {
        kind: TraceStepKind.REPLICA,
        state: TraceState.OK,
        replicas: [
          { service: "web", serverId: "srv_1", serverName: "web-1", healthy: true, local: true, inFlight: 2 },
          {
            service: "web",
            serverId: "srv_2",
            serverName: "web-2",
            healthy: true,
            meshPath: "public_ipv4",
            inFlight: 1,
          },
        ],
      },
    ],
  });
  const base: MessageInitShape<typeof RequestTraceSchema> = {
    domain: "shop.example.com",
    path: "/cart",
    readAt: timestampFromDate(new Date("2026-12-20T12:00:00Z")),
    result: { state: TraceState.OK, ingressCount: 2, replicaCount: 2, of: 2 },
    steps: [
      {
        kind: TraceStepKind.DNS,
        state: TraceState.OK,
        addresses: [
          { address: "192.0.2.1", serverId: "srv_1", serverName: "web-1" },
          { address: "192.0.2.2", serverId: "srv_2", serverName: "web-2" },
        ],
      },
      {
        kind: TraceStepKind.ROUTE,
        state: TraceState.OK,
        route: { path: "", service: "web", project: "shop", environment: "production" },
      },
    ],
    ingress: [ingress("srv_1", "web-1"), ingress("srv_2", "web-2")],
    unknowns: [{ kind: TraceUnknownKind.WHICH_REPLICA }, { kind: TraceUnknownKind.APP_ANSWER }],
  };
  return create(RequestTraceSchema, { ...base, ...over } as MessageInitShape<typeof RequestTraceSchema>);
}

async function trace(result: RequestTrace, url = "https://shop.example.com/cart") {
  const traceRequest = vi.fn(() => ({ trace: result }));
  const onOpenTraffic = vi.fn();
  renderWithApi(<TraceRequest domain="shop.example.com" onOpenTraffic={onOpenTraffic} />, {
    domains: { traceRequest },
  });
  const field = screen.getByRole("textbox", { name: "URL to trace" });
  await userEvent.clear(field);
  await userEvent.type(field, url);
  await userEvent.click(screen.getByRole("button", { name: "Trace" }));
  await screen.findByRole("status");
  return { traceRequest, onOpenTraffic };
}

describe("tracing a request", () => {
  it("asks for the URL typed and says where the request goes", async () => {
    const { traceRequest } = await trace(aTrace());
    expect(traceRequest).toHaveBeenCalledWith(
      expect.objectContaining({ url: "https://shop.example.com/cart" }),
      expect.anything(),
    );
    expect(screen.getByRole("status")).toHaveTextContent("Goes through 2 servers to 2 replicas");
    expect(screen.getByText("192.0.2.1 (web-1) · 192.0.2.2 (web-2)")).toBeInTheDocument();
    expect(screen.getByText("To web in shop / production")).toBeInTheDocument();
    expect(
      screen.getByText("Can't tell from here: which replica a request gets and what the app answers."),
    ).toBeInTheDocument();
    // Trace again, once it has traced.
    expect(screen.getByRole("button", { name: "Trace again" })).toBeInTheDocument();
  });

  // Each failing row of ADR 0144's table leads with its fact, consequence and fix.
  it.each([
    [
      TraceProblem.DNS_FOREIGN,
      TraceStepKind.DNS,
      "DNS sends shop.example.com to 198.51.100.7, which isn't one of your servers.",
      "Open Traffic path",
    ],
    [TraceProblem.DNS_NO_ANSWER, TraceStepKind.DNS, "DNS doesn't answer for shop.example.com.", "Open Traffic path"],
    [
      TraceProblem.CERTIFICATE_NOT_TAKEN,
      TraceStepKind.CERTIFICATE,
      "web-2 hasn't taken shop.example.com's current certificate yet.",
      "Open Traffic path",
    ],
    [TraceProblem.REPLICA_NONE, TraceStepKind.REPLICA, "web-2 has no replica it can reach.", "Open Traffic path"],
  ])("says %s as a fact with its fix", async (problem, step, fact, fix) => {
    const t = aTrace({
      dnsMode: TraceDnsMode.KEPT,
      result: {
        state: TraceState.PROBLEM,
        step,
        problem,
        servers: 1,
        of: 2,
        serverId: "srv_2",
        serverName: "web-2",
        address: "198.51.100.7",
      },
    });
    t.steps[0]?.addresses.push({
      address: "198.51.100.7",
      serverId: "",
      serverName: "",
      private: false,
      $typeName: "dockwell.v1.TraceAddress",
    });
    const { onOpenTraffic } = await trace(t);
    const line = screen.getByRole("status");
    expect(line).toHaveTextContent(fact);
    await userEvent.click(within(line).getByRole("button", { name: fix }));
    expect(onOpenTraffic).toHaveBeenCalledWith("shop.example.com");
  });

  it("names how many servers share a failing step, and lets you look through each", async () => {
    const t = aTrace({
      result: {
        state: TraceState.PROBLEM,
        step: TraceStepKind.INGRESS,
        problem: TraceProblem.INGRESS_NOT_SERVING,
        servers: 2,
        of: 3,
        serverId: "srv_2",
        serverName: "web-2",
      },
    });
    const bad = t.ingress[1];
    if (bad?.steps[0]) {
      bad.steps[0].state = TraceState.PROBLEM;
      bad.steps[0].problem = TraceProblem.INGRESS_NOT_SERVING;
      bad.steps[0].trafficProblem = TrafficProblem.NOT_SERVING;
      bad.state = TraceState.PROBLEM;
    }
    t.ingress.reverse();
    await trace(t);
    expect(screen.getByRole("status")).toHaveTextContent("web-2 doesn't serve shop.example.com.");
    expect(screen.getByRole("status")).toHaveTextContent("on 2 of 3 servers");
    expect(screen.getByText("It doesn't answer for the domain with its certificate")).toBeInTheDocument();
    await userEvent.selectOptions(screen.getByRole("combobox", { name: "Ingress server" }), "srv_1");
    expect(screen.queryByText("It doesn't answer for the domain with its certificate")).not.toBeInTheDocument();
  });

  it("says a capped trace used DNS as read before, and until when", async () => {
    await trace(
      aTrace({
        dnsStored: true,
        limitedUntil: timestampFromDate(new Date("2026-12-20T12:01:00Z")),
      }),
    );
    expect(screen.getByText(/^This uses DNS as read at .+\. Trace again after .+\.$/)).toBeInTheDocument();
  });

  it("shows what the route answers before the app, and redirects it followed", async () => {
    const t = aTrace();
    const route = t.steps[1];
    if (route?.route) {
      route.state = TraceState.NOTE;
      route.problem = TraceProblem.ROUTE_SIGN_IN;
      route.route.signIn = true;
    }
    t.hops = [
      {
        $typeName: "dockwell.v1.TraceHop",
        url: "https://docs.example.com/",
        domain: "docs.example.com",
        stopped: TraceProblem.REDIRECT_ELSEWHERE,
      },
    ];
    await trace(t);
    expect(screen.getByText("Asks visitors to sign in first")).toBeInTheDocument();
    expect(screen.getByText(/not followed: not one of your domains/)).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent("Goes through 2 servers to 2 replicas");
  });

  it("says a refused URL in the control plane's words", async () => {
    renderWithApi(<TraceRequest domain="shop.example.com" />, {
      domains: {
        traceRequest: () => {
          throw new ConnectError(
            "dockwell doesn't serve shop.example.net. Trace a domain from your Domains list",
            Code.NotFound,
          );
        },
      },
    });
    await userEvent.click(screen.getByRole("button", { name: "Trace" }));
    expect(await screen.findByText(/Trace a domain from your Domains list/)).toHaveAttribute("role", "alert");
  });

  it("opens from Domains with the URL field first", async () => {
    renderWithApi(<TraceSheet onClose={() => {}} />, { domains: { traceRequest: () => ({ trace: aTrace() }) } });
    expect(await screen.findByRole("textbox", { name: "URL to trace" })).toHaveFocus();
  });

  // Each DNS fix is worded by who keeps the records (review M6): Dockwell takes a
  // failing server out where it keeps them, and records you keep you copy and set.
  it("words a server that's down by who keeps the records", async () => {
    const down = (dnsMode: TraceDnsMode) =>
      aTrace({
        dnsMode,
        ownerRecords: ["shop.example.com. 60 IN A 192.0.2.1"],
        result: {
          state: TraceState.PROBLEM,
          step: TraceStepKind.INGRESS,
          problem: TraceProblem.INGRESS_DOWN,
          servers: 1,
          of: 2,
          serverId: "srv_2",
          serverName: "web-2",
        },
      });
    await trace(down(TraceDnsMode.KEPT));
    expect(screen.getByRole("status")).toHaveTextContent("until its records are out, within 30 s");
    document.body.innerHTML = "";
    await trace(down(TraceDnsMode.OWNER));
    expect(screen.getByRole("status")).toHaveTextContent("until it's back, or until you remove its address from DNS");
    expect(screen.getByRole("status")).not.toHaveTextContent("within 30 s");
  });

  it("offers the records to copy for a domain whose records you keep", async () => {
    const t = aTrace({
      dnsMode: TraceDnsMode.OWNER,
      ownerRecords: ["shop.example.com. 60 IN A 192.0.2.1", "shop.example.com. 60 IN A 192.0.2.2"],
      result: {
        state: TraceState.PROBLEM,
        step: TraceStepKind.DNS,
        problem: TraceProblem.DNS_MISSING_SERVER,
        serverName: "web-2",
        address: "192.0.2.2",
        of: 2,
      },
    });
    const write = vi.fn(() => Promise.resolve());
    Object.defineProperty(navigator, "clipboard", { value: { writeText: write }, configurable: true });
    await trace(t);
    const line = screen.getByRole("status");
    expect(line).toHaveTextContent("Add 192.0.2.2 to shop.example.com's DNS.");
    await userEvent.click(within(line).getByRole("button", { name: "Copy records" }));
    expect(write).toHaveBeenCalledWith("shop.example.com. 60 IN A 192.0.2.1\nshop.example.com. 60 IN A 192.0.2.2");
  });

  it("names a third server DNS sends visitors to", async () => {
    await trace(
      aTrace({
        dnsMode: TraceDnsMode.KEPT,
        result: {
          state: TraceState.PROBLEM,
          step: TraceStepKind.DNS,
          problem: TraceProblem.DNS_NOT_INGRESS,
          serverName: "web-3",
          address: "192.0.2.3",
          of: 2,
        },
      }),
    );
    expect(screen.getByRole("status")).toHaveTextContent(
      "DNS sends shop.example.com to 192.0.2.3, web-3's, which doesn't serve it.",
    );
  });

  it("opens the domain's app to add a route where no route answers", async () => {
    const t = aTrace({
      serviceId: "svc_web",
      environmentId: ENV,
      result: { state: TraceState.PROBLEM, step: TraceStepKind.ROUTE, problem: TraceProblem.ROUTE_NONE, of: 2 },
    });
    renderWithApi(<TraceRequest domain="shop.example.com" />, {
      domains: { traceRequest: () => ({ trace: t }) },
      services: { listServices: () => ({ services: [anApp("web", "nginx:1.27")] }) },
      resources: places(),
    });
    await userEvent.click(screen.getByRole("button", { name: "Trace" }));
    await userEvent.click(await within(await screen.findByRole("status")).findByRole("button", { name: "Add route" }));
    expect(await screen.findByRole("dialog", { name: /^Add a domain/ })).toBeInTheDocument();
  });

  it("says an unresolved step as unresolved, never as passing", async () => {
    await trace(aTrace({ result: { state: TraceState.UNKNOWN, step: TraceStepKind.CERTIFICATE, of: 2 } }));
    expect(screen.getByRole("status")).toHaveTextContent("shop.example.com's certificate isn't issued yet.");
    expect(screen.getByRole("status")).not.toHaveTextContent("Goes through");
  });

  // The agent's own words reach an install admin alone; anyone else reads the code (review H1).
  it("words an ingress problem by its code where its words aren't given", async () => {
    const t = aTrace({
      result: {
        state: TraceState.PROBLEM,
        step: TraceStepKind.INGRESS,
        problem: TraceProblem.INGRESS_NOT_SERVING,
        servers: 1,
        of: 2,
        serverId: "srv_1",
        serverName: "web-1",
      },
    });
    const step = t.ingress[0]?.steps[0];
    if (step) {
      step.state = TraceState.PROBLEM;
      step.trafficProblem = TrafficProblem.INGRESS;
      step.ingressProblem = IngressProblem.SUBNET_TAKEN;
    }
    await trace(t);
    expect(screen.getByText("Another network holds its ingress network's addresses")).toBeInTheDocument();
  });

  it("says a capped trace has no reading yet, and how old a server's word is", async () => {
    const t = aTrace({ limitedUntil: timestampFromDate(new Date("2026-12-20T12:01:00Z")), dnsStored: true });
    t.readAt = undefined;
    const replica = t.ingress[0]?.steps[2];
    if (replica && t.ingress[0]) {
      replica.state = TraceState.UNKNOWN;
      t.ingress[0].statusReadAt = timestampFromDate(new Date("2026-12-20T11:58:00Z"));
    }
    await trace(t);
    expect(screen.getByText(/^No reading yet\. Trace again after .+\.$/)).toBeInTheDocument();
    expect(screen.getByText(/^As web-1 said at .+, over 30 s ago$/)).toBeInTheDocument();
  });

  // Add route waits for the environment to resolve, and for the caller to be able to
  // plan there: a viewer here who develops elsewhere never gets it (#1282).
  it.each([
    ["a viewer of the domain's project", ENV],
    ["an environment the panel can't resolve", "env_gone"],
  ])("keeps Add route from %s", async (_, environmentId) => {
    const t = aTrace({
      serviceId: "svc_web",
      environmentId,
      result: { state: TraceState.PROBLEM, step: TraceStepKind.ROUTE, problem: TraceProblem.ROUTE_NONE, of: 2 },
    });
    const viewer = authState({
      grants: [
        { projectId: "prj_1", role: Role.VIEWER },
        { projectId: "prj_elsewhere", role: Role.DEVELOPER },
      ],
    });
    renderWithApi(<TraceRequest domain="shop.example.com" />, {
      domains: { traceRequest: () => ({ trace: t }) },
      services: { listServices: () => ({ services: [anApp("web", "nginx:1.27")] }) },
      resources: places(),
      auth: { getAuthState: () => viewer },
    });
    await userEvent.click(screen.getByRole("button", { name: "Trace" }));
    expect(await screen.findByRole("status")).toHaveTextContent("No route of shop.example.com answers /cart.");
    expect(screen.queryByRole("button", { name: "Add route" })).toBeNull();
  });

  it("words a pending step by the step that's pending", async () => {
    await trace(
      aTrace({
        result: {
          state: TraceState.PENDING,
          step: TraceStepKind.REPLICA,
          serverId: "srv_2",
          serverName: "web-2",
          of: 2,
        },
      }),
    );
    expect(screen.getByRole("status")).toHaveTextContent("web-2 didn't say in time which replicas it reaches");
    expect(screen.getByRole("status")).not.toHaveTextContent("DNS");
  });

  it("says a private address public DNS gives as a private address", async () => {
    const t = aTrace({
      dnsMode: TraceDnsMode.KEPT,
      result: {
        state: TraceState.PROBLEM,
        step: TraceStepKind.DNS,
        problem: TraceProblem.DNS_FOREIGN,
        privateAddress: true,
        of: 2,
      },
    });
    t.steps[0]?.addresses.push(create(TraceAddressSchema, { private: true }));
    await trace(t);
    expect(screen.getByRole("status")).toHaveTextContent(
      "DNS sends shop.example.com to a private address, which isn't one of your servers.",
    );
    expect(screen.getByText(/a private address \(not yours\)/)).toBeInTheDocument();
  });

  it("says Cloudflare's proxy has drifted", async () => {
    await trace(
      aTrace({
        dnsMode: TraceDnsMode.KEPT,
        result: {
          state: TraceState.PROBLEM,
          step: TraceStepKind.DNS,
          problem: TraceProblem.DNS_PROXY_DRIFT,
          address: "192.0.2.9",
          of: 2,
        },
      }),
    );
    expect(screen.getByRole("status")).toHaveTextContent(
      "DNS answers shop.example.com with 192.0.2.9, which isn't Cloudflare's.",
    );
  });
});
