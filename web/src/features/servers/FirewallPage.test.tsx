// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code } from "@connectrpc/connect";
import type { GetServerFirewallResponseSchema } from "@dockwell/api";
import {
  ChangeSchema,
  ChangeState,
  Connection,
  DockwellFirewallRuleSchema,
  FirewallAction,
  FirewallToolKind,
  FirewallVerdict,
  type GetServerFirewallResponse,
  ListenerReach,
  ListenerReachReason,
  PlanAction,
  PlanNoteSchema,
  type ProposeChangeRequest,
  Protocol,
  Role,
  UfwRefusalReason,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { expectAccessible } from "../../test/a11y";
import { authError, authState, mira } from "../../test/auth";
import { webPlanned } from "../../test/changes";
import { type Api, feed, onPhone, quietWatch, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { readRuleFile, writeRuleFile } from "./FirewallRules";

const hz1 = aServer({ id: "srv_1", name: "hz-1" });

const ufw = {
  kind: FirewallToolKind.UFW,
  active: true,
  defaultInbound: FirewallVerdict.DENY,
  rules: [
    { verdict: FirewallVerdict.ALLOW, port: "22/tcp", app: "OpenSSH" },
    { verdict: FirewallVerdict.ALLOW, port: "80,443/tcp", comment: "web" },
    { verdict: FirewallVerdict.ALLOW, port: "443/tcp", interface: "eth0" },
    { verdict: FirewallVerdict.ALLOW, port: "9000/tcp", destination: "203.0.113.5" },
    { verdict: FirewallVerdict.ALLOW, port: "5432/tcp", source: "203.0.113.0/24" },
  ],
};

// Docker lists a port published on every address once for IPv4 and once for IPv6;
// on a network without IPv6, its proxy takes the IPv6 one.
const published = [
  { container: "shop-web-1", hostIp: "0.0.0.0", hostPort: 8080, protocol: "tcp", containerPort: 80 },
  { container: "shop-web-1", hostIp: "::", hostPort: 8080, protocol: "tcp", containerPort: 80, proxied: true },
  { container: "metrics-1", hostIp: "127.0.0.1", hostPort: 9100, protocol: "tcp", containerPort: 9100 },
];

type Firewall = MessageInitShape<typeof GetServerFirewallResponseSchema>["firewall"];

async function renderFirewall(
  firewall: Firewall | Error,
  server = hz1,
  api: Api = {},
  dockwell: Omit<MessageInitShape<typeof GetServerFirewallResponseSchema>, "firewall"> = {},
) {
  const watch = feed<WatchServersResponse>();
  watch.push(changed(server), snapshotComplete);
  const getServerFirewall = vi.fn(() => {
    if (firewall instanceof Error) throw firewall;
    return { firewall: { time: timestampFromDate(new Date()), ...firewall }, ...dockwell } as GetServerFirewallResponse;
  });
  const rendered = renderAt("/servers/srv_1/firewall", {
    ...api,
    servers: { watchServers: watch.stream },
    firewall: { ...api.firewall, getServerFirewall },
  });
  await screen.findByRole("heading", { level: 1, name: "hz-1" });
  return { ...rendered, getServerFirewall };
}

const rowsOf = (panel: HTMLElement) =>
  within(panel)
    .getAllByRole("row")
    .slice(1)
    .map((r) => r.textContent);

afterEach(() => {
  activateLocale("en");
  vi.unstubAllGlobals();
});

describe("a server's Firewall tab", () => {
  it("offers a revision for the reviewed ufw rules and policy", async () => {
    const evidence = "a".repeat(64);
    const proposeChange = vi.fn((_change: ProposeChangeRequest) => {
      throw new Error("Plan captured");
    });
    await renderFirewall(
      {
        tools: [
          {
            ...ufw,
            ufwTakeover: {
              evidence,
              rules: [
                {
                  name: "ufw-001",
                  rule: { port: 2222, action: FirewallAction.ALLOW, protocol: Protocol.TCP, sources: ["192.0.2.0/24"] },
                },
              ],
            },
          },
        ],
      },
      hz1,
      { changes: { proposeChange } },
    );
    await userEvent.click(await screen.findByRole("button", { name: "Take these over" }));
    await waitFor(() => expect(proposeChange).toHaveBeenCalledOnce());
    const asked = proposeChange.mock.calls[0]?.[0];
    expect(asked?.summary).toBe("Take over ufw on hz-1");
    expect(asked?.edits).toMatchObject([
      {
        resource: { kind: "firewall.rule", scope: "srv_1", name: "ufw-001" },
        mustCreate: true,
        spec: { kind: { case: "firewallRule", value: { port: 2222, sources: ["192.0.2.0/24"] } } },
      },
      {
        resource: { kind: "firewall.policy", scope: "srv_1", name: "default" },
        spec: { kind: { case: "firewallPolicy", value: { denyEverythingElse: true, ufwEvidence: evidence } } },
      },
    ]);
  });

  it("keeps ufw read-only and names the rule that blocks takeover", async () => {
    await renderFirewall({
      tools: [{ ...ufw, ufwTakeover: { refusalReason: UfwRefusalReason.RULE, ruleNumber: 2 } }],
    });
    const panel = await screen.findByRole("region", { name: "ufw" });
    expect(panel).toHaveTextContent("Dockwell can't preserve ufw rule 2, so the rules stay read-only.");
    expect(within(panel).queryByRole("button", { name: "Take these over" })).toBeNull();
  });

  it("words the refusal for a Docker server", async () => {
    await renderFirewall({ tools: [{ ...ufw, ufwTakeover: { refusalReason: UfwRefusalReason.DOCKER } }] });
    const panel = await screen.findByRole("region", { name: "ufw" });
    expect(panel).toHaveTextContent("Docker manages this server's firewall chains, so ufw stays read-only.");
    expect(within(panel).queryByRole("button", { name: "Take these over" })).toBeNull();
  });

  it("offers one action to review the waiting ufw takeover", async () => {
    const change = webPlanned();
    const requested: string[] = [];
    await renderFirewall(
      {
        tools: [{ ...ufw, ufwTakeover: { refusalReason: UfwRefusalReason.WAITING } }],
        dockwell: {
          waitingChange: change.id,
          waitingPolicy: { denyEverythingElse: true, ufwEvidence: "verified" },
          waitingRules: [{ name: "ufw-001", rule: { port: 22, action: FirewallAction.ALLOW, protocol: Protocol.TCP } }],
        },
      },
      hz1,
      {
        changes: {
          getChange: ({ id }) => {
            requested.push(id);
            return { change };
          },
          watchChange: quietWatch,
        },
      },
    );
    const panel = await screen.findByRole("region", { name: "ufw" });
    expect(panel).toHaveTextContent("A firewall change is waiting for Keep.");
    const managed = screen.getByRole("region", { name: "Dockwell's rules" });
    expect(managed).not.toHaveTextContent("until its agent is up");
    expect(screen.getAllByRole("button", { name: "Review change" })).toHaveLength(1);
    await userEvent.click(within(managed).getByRole("button", { name: "Review change" }));
    expect(await screen.findByRole("dialog", { name: "Review plan" })).toBeVisible();
    expect(requested).toEqual([change.id]);
  });

  it("shows the imported ufw policy while takeover waits for Keep", async () => {
    await renderFirewall({
      tools: [{ ...ufw, ufwTakeover: { refusalReason: UfwRefusalReason.WAITING } }],
      dockwell: {
        waitingChange: "chg_takeover",
        waitingPolicy: { denyEverythingElse: true, ufwEvidence: "verified" },
      },
    });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    expect(panel).toHaveTextContent("The imported ufw policy is waiting for Keep.");
    expect(within(panel).getByRole("button", { name: "Review change" })).toBeVisible();
    expect(within(panel).queryByRole("switch", { name: /Deny everything else/ })).toBeNull();
    expect(panel).not.toHaveTextContent("loads before networking at startup");
  });

  it("shows a pending rule change after the ufw takeover was kept", async () => {
    const policy = { denyEverythingElse: true, ufwEvidence: "verified" };
    const ssh = { name: "ufw-001", rule: { port: 22, action: FirewallAction.ALLOW, protocol: Protocol.TCP } };
    await renderFirewall({
      tools: [{ ...ufw, active: false }],
      dockwell: {
        policy,
        rules: [ssh],
        waitingChange: "chg_add_https",
        waitingPolicy: policy,
        waitingRules: [
          ssh,
          { name: "allow-https", rule: { port: 443, action: FirewallAction.ALLOW, protocol: Protocol.TCP } },
        ],
      },
    });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    expect(panel).toHaveTextContent("The imported ufw policy filters incoming traffic.");
    expect(panel).toHaveTextContent("A change to this firewall waits for you to keep it");
    expect(within(panel).getByRole("button", { name: "Review change" })).toBeVisible();
    expect(panel).not.toHaveTextContent("The imported ufw policy is waiting for Keep.");
    expect(rowsOf(panel)).toContain("Allow443/tcpAnywhereNothing listensWaiting for Keep");
  });

  it("reads the firewall again when the takeover plan closes", async () => {
    const { getServerFirewall } = await renderFirewall(
      { tools: [{ ...ufw, ufwTakeover: { evidence: "a".repeat(64) } }] },
      hz1,
      {
        changes: {
          proposeChange: () => ({ change: webPlanned() }),
          discardChange: () => ({}),
          watchChange: quietWatch,
        },
      },
    );
    await userEvent.click(await screen.findByRole("button", { name: "Take these over" }));
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const before = getServerFirewall.mock.calls.length;
    await userEvent.click(within(sheet).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(getServerFirewall).toHaveBeenCalledTimes(before + 1));
  });

  it("stacks each ufw rule's source and comment under its port on a phone", async () => {
    onPhone();
    await renderFirewall({
      tools: [{ ...ufw, rules: [{ ...ufw.rules[4], verdict: FirewallVerdict.ALLOW, comment: "Office" }] }],
    });
    const panel = await screen.findByRole("region", { name: "ufw" });
    expect(
      within(panel)
        .getAllByRole("columnheader")
        .map((header) => header.textContent),
    ).toEqual(["Rule", "Used by"]);
    expect(within(panel).getByRole("cell", { name: /Allow 5432\/tcp/ })).toHaveTextContent("203.0.113.0/24");
    expect(within(panel).getByRole("cell", { name: /Allow 5432\/tcp/ })).toHaveTextContent("Office");
  });

  it("lists the firewall already there, read-only, with its default, its rules as ufw says them, and what uses each", async () => {
    const withShop = {
      ...ufw,
      rules: [...ufw.rules, { verdict: FirewallVerdict.ALLOW, port: "8000:8100/tcp" }],
    };
    await renderFirewall(
      {
        tools: [withShop],
        published,
        listening: [
          { address: "0.0.0.0", port: 22, protocol: "tcp", reach: ListenerReach.OPEN, decidedBy: "ufw" },
          { address: "::", port: 5432, protocol: "tcp", reach: ListenerReach.SOME, decidedBy: "ufw" },
        ],
      },
      hz1,
      { firewall: { getServerSsh: () => ({ ssh: { ports: [22] } }) } },
    );
    const panel = await screen.findByRole("region", { name: "ufw" });
    expect(panel).toHaveTextContent("On · read-only, as Dockwell didn't make it");
    expect(within(panel).queryByRole("button", { name: "Take these over" })).toBeNull();
    expect(panel).toHaveTextContent("It drops what no rule lets in.");
    expect(
      within(panel)
        .getAllByRole("columnheader")
        .map((h) => h.textContent),
    ).toEqual(["Action", "Port", "From", "Used by"]);
    // A rule's note sits under where it lets in from.
    await waitFor(() =>
      expect(rowsOf(panel)).toEqual([
        "Allow22/tcp (OpenSSH)AnywhereSSH",
        "Allow80,443/tcpAnywherewebNothing listens",
        "Allow443/tcp on eth0AnywhereNothing listens",
        "Allow203.0.113.5 9000/tcpAnywhereNothing listens",
        "Allow5432/tcp203.0.113.0/24The server itself",
        "Allow8000:8100/tcpAnywhereshop-web-1",
      ]),
    );
    expect(screen.getByRole("link", { name: "Firewall" })).toHaveAttribute("aria-current", "page");
  });

  it("says how far what listens reaches past the firewalls that cover it, and why when it can't tell", async () => {
    const at = (port: number, address = "0.0.0.0") => ({ address, port, protocol: "tcp" });
    const unknown = (port: number, reason: ListenerReachReason, decidedBy: string) => ({
      ...at(port),
      reach: ListenerReach.UNKNOWN,
      decidedBy,
      reason,
    });
    await renderFirewall({
      tools: [ufw],
      listening: [
        { ...at(22), reach: ListenerReach.OPEN, decidedBy: "ufw" },
        { ...at(22, "::"), reach: ListenerReach.OPEN, decidedBy: "ufw", ipv6Only: true },
        {
          ...at(68),
          protocol: "udp",
          reach: ListenerReach.OPEN,
          decidedBy: "ufw",
          reason: ListenerReachReason.BUILT_IN,
        },
        { ...at(443, "10.0.0.5"), reach: ListenerReach.SOME, decidedBy: "ufw", interfaces: ["eth0"] },
        { ...at(5432, "::"), reach: ListenerReach.SOME, decidedBy: "ufw", sources: ["203.0.113.0/24"] },
        { ...at(3306, "10.0.0.5"), reach: ListenerReach.CLOSED, decidedBy: "ufw" },
        { ...at(6379), reach: ListenerReach.OPEN },
        unknown(7000, ListenerReachReason.APP_PROFILE, "ufw"),
        unknown(7001, ListenerReachReason.SERVICE, "firewalld"),
        unknown(7002, ListenerReachReason.RICH_RULE, "firewalld"),
        unknown(7003, ListenerReachReason.DESTINATION, "ufw"),
        unknown(7004, ListenerReachReason.ZONES, "firewalld"),
        unknown(7005, ListenerReachReason.UNREADABLE, "nftables"),
        unknown(7006, ListenerReachReason.OTHER_RULES, "nftables inet filter"),
        unknown(7007, ListenerReachReason.DOCKER_UNKNOWN, "ufw"),
      ],
    });
    const panel = await screen.findByRole("region", { name: "What listens on hz-1" });
    expect(
      within(panel)
        .getAllByRole("columnheader")
        .map((h) => h.textContent),
    ).toEqual(["Port", "Address", "Reach"]);
    expect(rowsOf(panel)).toEqual([
      // sshd's IPv6 socket is apart from its IPv4 one; Postgres's on "::" alone takes IPv4 too.
      "22/tcpEvery IPv4 addressOpen, as ufw allows it",
      "22/tcpEvery IPv6 addressOpen, as ufw allows it",
      "68/udpEvery IPv4 addressOpen to what ufw always lets in on this port: DHCP replies, or local discovery",
      "443/tcp10.0.0.5Only on eth0, as ufw says",
      "5432/tcpEvery addressOnly from 203.0.113.0/24, as ufw says",
      "6379/tcpEvery IPv4 addressOpen: nothing here closes it",
      "7000/tcpEvery IPv4 addressCan't tell: a ufw rule names an app profile without saying its ports",
      "7001/tcpEvery IPv4 addressCan't tell: firewalld lets in a service Dockwell doesn't know the ports of",
      "7002/tcpEvery IPv4 addressCan't tell: firewalld's rich rules for it run first, and Dockwell doesn't weigh them",
      "7003/tcpEvery IPv4 addressCan't tell: ufw lets it in to one of the server's addresses alone",
      "7004/tcpEvery IPv4 addressCan't tell: firewalld's zones treat it apart, by the interface traffic arrives on",
      "7005/tcpEvery IPv4 addressCan't tell: Dockwell can't read nftables",
      "7006/tcpEvery IPv4 addressCan't tell: rules in nftables inet filter may drop it, and Dockwell doesn't weigh them one by one",
      "7007/tcpEvery IPv4 addressCan't tell: Docker isn't answering, and this may be a port it publishes, which ufw doesn't cover",
    ]);
    // What a firewall closes needs no look, so it's a step away, after the rest.
    await userEvent.setup().click(within(panel).getByRole("button", { name: "Show 1 closed port" }));
    expect(rowsOf(panel).at(-1)).toBe("3306/tcp10.0.0.5Closed by ufw");
    expect(within(panel).queryByRole("button", { name: /closed port/ })).toBeNull();
  });

  it("says a socket on :: takes IPv6 alone as the agent says, with Docker's IPv4 socket left out as published", async () => {
    await renderFirewall({
      tools: [ufw],
      published,
      // Docker's proxy on IPv6, as the agent sends it: its IPv4 socket goes past the rules, so it isn't here.
      listening: [
        {
          address: "::",
          port: 8080,
          protocol: "tcp",
          ipv6Only: true,
          reach: ListenerReach.CLOSED,
          decidedBy: "firewalld",
        },
      ],
    });
    const panel = await screen.findByRole("region", { name: "What listens on hz-1" });
    expect(panel).toHaveTextContent("Its one port is closed by a firewall.");
    await userEvent.setup().click(within(panel).getByRole("button", { name: "Show 1 closed port" }));
    expect(rowsOf(panel)).toEqual(["8080/tcpEvery IPv6 addressClosed by firewalld"]);
  });

  it("says every port in words, in English and Chinese", async () => {
    const anyPort = {
      ...ufw,
      rules: [
        { verdict: FirewallVerdict.ALLOW, port: "Anywhere", source: "198.51.100.9" },
        { verdict: FirewallVerdict.DENY, port: "Anywhere/udp", interface: "eth1" },
      ],
    };
    const { unmount } = await renderFirewall({ tools: [anyPort] });
    expect(rowsOf(await screen.findByRole("region", { name: "ufw" }))).toEqual([
      "AllowAny port198.51.100.9",
      "DenyAny udp port on eth1Anywhere",
    ]);
    unmount();
    await activateLocale("zh-CN");
    await renderFirewall({ tools: [anyPort] });
    const rows = rowsOf(await screen.findByRole("region", { name: "ufw" }));
    expect(rows[0]).toContain("任意端口");
    expect(rows.join(" ")).not.toContain("Anywhere");
  });

  it("lists the ports Docker publishes, what its proxy takes, and the rules in DOCKER-USER", async () => {
    await renderFirewall({ tools: [ufw], published, dockerUserRules: 2 });
    const panel = await screen.findByRole("region", { name: "Ports Docker publishes" });
    // Said for the one port past loopback that Docker's proxy doesn't take, 8080 on 0.0.0.0.
    expect(panel).toHaveTextContent("ufw and firewalld don't cover 1 port here, as Docker forwards it first.");
    expect(panel).toHaveTextContent(
      "Docker's DOCKER-USER chain holds 2 rules, which filter these, and which Dockwell doesn't weigh one by one.",
    );
    expect(rowsOf(panel)).toEqual([
      "8080/tcpEvery IPv4 addressshop-web-180",
      "8080/tcpEvery IPv6 addressThrough Docker's proxy, so the input rules cover it.shop-web-180",
      "9100/tcp127.0.0.1metrics-19100",
    ]);
  });

  it("reads firewalld zone by zone, with what each takes and its rich rules", async () => {
    await renderFirewall({
      tools: [
        {
          kind: FirewallToolKind.FIREWALLD,
          name: "public",
          active: true,
          defaultZone: true,
          interfaces: ["eth0"],
          defaultInbound: FirewallVerdict.REJECT,
          rules: [{ verdict: FirewallVerdict.ALLOW, port: "ssh" }],
          other: ['rule family="ipv6" source address="2001:db8::/32" port port="5432" protocol="tcp" accept'],
        },
        {
          kind: FirewallToolKind.FIREWALLD,
          name: "trusted",
          active: true,
          sources: ["10.0.0.0/8"],
          defaultInbound: FirewallVerdict.ALLOW,
        },
      ],
    });
    const pub = await screen.findByRole("region", { name: "firewalld, zone public" });
    expect(pub).toHaveTextContent("Default zone · read-only");
    expect(pub).toHaveTextContent(
      "It takes traffic on eth0. It takes what no other zone does. It turns away what no rule lets in.",
    );
    expect(pub).toHaveTextContent("Rich rules, which run before the rest");
    expect(pub).toHaveTextContent('source address="2001:db8::/32"');
    expect(screen.getByRole("region", { name: "firewalld, zone trusted" })).toHaveTextContent(
      "It takes traffic from 10.0.0.0/8. It lets in what no rule turns away.",
    );
  });

  it("puts the kernel's other rules in one panel below what listens, and never says nothing filters while one can't be read", async () => {
    const { container } = await renderFirewall({
      tools: [
        {
          kind: FirewallToolKind.NFTABLES,
          name: "inet filter",
          active: true,
          ruleCount: 3,
          inputPolicy: FirewallVerdict.DENY,
          inputRules: 3,
        },
        { kind: FirewallToolKind.IPTABLES_LEGACY, name: "IPv4", active: true, ruleCount: 2, inputRules: 1 },
        {
          kind: FirewallToolKind.IPTABLES_LEGACY,
          name: "IPv6",
          unreadable: "Dockwell can't read iptables-legacy (IPv6): it didn't answer within 10s",
        },
      ],
      listening: [
        {
          address: "0.0.0.0",
          port: 22,
          protocol: "tcp",
          reach: ListenerReach.UNKNOWN,
          decidedBy: "nftables inet filter",
          reason: ListenerReachReason.OTHER_RULES,
        },
      ],
    });
    const other = await screen.findByRole("region", { name: "The kernel's other rules" });
    expect(rowsOf(other)).toEqual([
      "nftables table inet filter3 rules. Its input chain drops what no rule lets in.",
      "iptables-legacy, IPv42 rules, 1 rule of them on what comes in.",
      "iptables-legacy, IPv6Dockwell can't read iptables-legacy (IPv6): it didn't answer within 10s.",
    ]);
    const regions = [...container.querySelectorAll("section[aria-labelledby], [role=region]")].map(
      (r) => r.getAttribute("aria-label") ?? r.querySelector("h2, h3")?.textContent,
    );
    expect(regions.indexOf("The kernel's other rules")).toBeGreaterThan(regions.indexOf("What listens on hz-1"));
    expect(screen.queryByText(/Nothing filters/)).toBeNull();
  });

  it("says why it couldn't read ufw in words that keep ufw's name, and when nothing filters what comes in", async () => {
    const { unmount } = await renderFirewall({
      tools: [
        {
          kind: FirewallToolKind.UFW,
          unreadable:
            "Dockwell can't read ufw: it needs root, and the agent doesn't run as root here. Run the agent as root, as the install script does",
        },
      ],
    });
    expect(await screen.findByRole("region", { name: "ufw" })).toHaveTextContent(
      "Dockwell can't read ufw: it needs root, and the agent doesn't run as root here. Run the agent as root, as the install script does.",
    );
    unmount();
    await renderFirewall({ tools: [{ kind: FirewallToolKind.UFW, active: false }] });
    expect(
      await screen.findByText(
        "Nothing filters what comes in to hz-1: it has no ufw, firewalld, nftables or iptables rules that could.",
      ),
    ).toBeVisible();
    expect(screen.queryByRole("region", { name: "Ports Docker publishes" })).toBeNull();
  });

  it("still says the firewalls when Docker doesn't answer, and why its ports are missing", async () => {
    await renderFirewall({
      tools: [ufw],
      publishedUnreadable: "Docker didn't say which ports it publishes: the engine is restarting",
    });
    expect(await screen.findByRole("region", { name: "ufw" })).toBeVisible();
    expect(screen.getByRole("region", { name: "Ports Docker publishes" })).toHaveTextContent(
      "Docker didn't say which ports it publishes: the engine is restarting.",
    );
  });

  it("says a role doesn't cover the firewall as every page does, and something that broke as that", async () => {
    const refused = await renderFirewall(
      authError(Code.PermissionDenied, "needs_role", "this needs the admin role on the install"),
    );
    const why = (await screen.findByText("Your role doesn't cover this")).closest(".dw-callout");
    expect(why).toHaveClass("dw-tone-warning");
    expect(why).toHaveTextContent("Your role doesn't let you do this here. Ask an admin to change your role.");
    refused.unmount();

    await renderFirewall(authError(Code.Internal, "", "the control plane couldn't complete the request"));
    const broke = (await screen.findByText("Dockwell can't read hz-1's firewall")).closest(".dw-callout");
    expect(broke).toHaveClass("dw-tone-critical");
    expect(broke).toHaveTextContent("The control plane couldn't complete the request");
  });

  it("says how to update an agent older than the control plane", async () => {
    await renderFirewall(
      authError(Code.FailedPrecondition, "agent_outdated", "the agent on hz-1 is older than the control plane"),
    );
    expect(await screen.findByText("hz-1's agent is outdated")).toBeVisible();
    expect(
      screen.getByText("The agent on hz-1 is older than the control plane, so it can't read the firewall."),
    ).toBeVisible();
    expect(screen.getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_1&action=upgrade",
    );
  });

  it("deduplicates identical unreachable errors across firewall, SSH, and fail2ban", async () => {
    const down = authError(Code.Unavailable, "unavailable", "the agent on hz-1 isn't connected");
    await renderFirewall(down, hz1, {
      firewall: {
        getServerSsh: () => {
          throw down;
        },
        getServerFail2ban: () => {
          throw down;
        },
      },
    });
    expect(await screen.findByText("Dockwell can't read hz-1's firewall")).toBeVisible();
    expect(screen.getAllByText("The agent on hz-1 isn't connected.")).toHaveLength(1);
    expect(screen.queryByRole("region", { name: "SSH" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Fail2ban" })).toBeNull();
  });

  it("asks nothing of a server that isn't reporting, and says so", async () => {
    const { getServerFirewall } = await renderFirewall(
      {},
      aServer({ id: "srv_1", name: "hz-1", connection: Connection.UNREACHABLE }),
    );
    expect(await screen.findByText("hz-1 is down, so what filters its traffic can't be read now.")).toBeVisible();
    expect(getServerFirewall).not.toHaveBeenCalled();
  });

  it("keeps reach on a phone's screen, with the address under the port", async () => {
    onPhone();
    await renderFirewall({
      tools: [ufw],
      published,
      listening: [{ address: "0.0.0.0", port: 22, protocol: "tcp", reach: ListenerReach.OPEN, decidedBy: "ufw" }],
    });
    const panel = await screen.findByRole("region", { name: "What listens on hz-1" });
    expect(
      within(panel)
        .getAllByRole("columnheader")
        .map((h) => h.textContent),
    ).toEqual(["Port", "Reach"]);
    expect(rowsOf(panel)).toEqual(["22/tcpEvery IPv4 addressOpen, as ufw allows it"]);
    const ports = screen.getByRole("region", { name: "Ports Docker publishes" });
    expect(
      within(ports)
        .getAllByRole("columnheader")
        .map((h) => h.textContent),
    ).toEqual(["Port", "Container"]);
    // Docker's proxy note sits on a line of its own, under the address.
    const proxied = within(ports).getByText("Through Docker's proxy, so the input rules cover it.");
    expect(proxied).toHaveClass("firewall-line");
    expect(proxied.previousElementSibling).toHaveTextContent("Every IPv6 address");
  });

  it("passes axe, and speaks Simplified Chinese", async () => {
    const { container, unmount } = await renderFirewall({ tools: [ufw], published });
    await screen.findByRole("region", { name: "ufw" });
    await expectAccessible(container);
    unmount();
    await activateLocale("zh-CN");
    await renderFirewall({
      tools: [ufw],
      published,
      listening: [{ address: "0.0.0.0", port: 22, protocol: "tcp", reach: ListenerReach.OPEN, decidedBy: "ufw" }],
    });
    expect(await screen.findByRole("region", { name: "Docker 发布的端口" })).toBeVisible();
    expect(screen.getAllByRole("columnheader", { name: "地址" }).length).toBeGreaterThan(0);
  });

  it("lists Dockwell's own rules, and plans adding, removing and the policy as changes", async () => {
    const user = userEvent.setup();
    const proposed = vi.fn((_req: ProposeChangeRequest) => ({}));
    await renderFirewall(
      {
        tools: [ufw],
        published,
        listening: [
          { address: "0.0.0.0", port: 443, protocol: "tcp", reach: ListenerReach.OPEN },
          { address: "0.0.0.0", port: 3000, protocol: "tcp", reach: ListenerReach.OPEN },
          { address: "127.0.0.1", port: 6379, protocol: "tcp", reach: ListenerReach.OPEN },
        ],
        dockwell: {
          rules: [
            {
              name: "allow-443",
              rule: { action: FirewallAction.ALLOW, protocol: Protocol.TCP, port: 443, sources: [], comment: "web" },
            },
            {
              name: "allow-8080",
              rule: { action: FirewallAction.ALLOW, protocol: Protocol.TCP, port: 8080, sources: [] },
            },
            {
              name: "deny-5432",
              rule: { action: FirewallAction.DENY, protocol: Protocol.TCP, port: 5432, sources: ["198.51.100.0/24"] },
            },
          ],
        },
      },
      hz1,
      {
        changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
      },
      { yourAddress: "198.51.100.23" },
    );
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    // Used by: what Docker publishes the port for, what listens there, or nothing.
    expect(rowsOf(panel)).toEqual([
      "Allow443/tcpAnywhereThe server itselfwebEditRemove",
      "Allow8080/tcpAnywhereshop-web-1EditRemove",
      "Deny5432/tcp198.51.100.0/24Nothing listensEditRemove",
    ]);
    expect(within(panel).getByRole("switch", { name: "Deny everything else" })).not.toBeChecked();
    // Until the boot unit ships, a reboot leaves them off for a few seconds, and the tab says so (ADR 0052).
    expect(panel).toHaveTextContent("As hz-1 starts, these are off until its agent is up, a few seconds in");

    await user.click(within(panel).getByRole("button", { name: "Add a rule" }));
    const add = await screen.findByRole("dialog", { name: "Add a firewall rule" });
    // What answers beyond the server and has no rule yet is one click away; loopback and ruled ports aren't offered.
    const offered = within(add).getByRole("list", { name: "What answers on hz-1" });
    expect(
      within(offered)
        .getAllByRole("button")
        .map((b) => b.textContent),
    ).toEqual(["3000/tcp"]);
    await user.click(within(offered).getByRole("button", { name: /3000\/tcp/ }));
    expect(within(add).getByLabelText("Port")).toHaveValue("3000");
    expect(within(offered).getByRole("button", { name: /3000\/tcp/ })).toHaveAttribute("aria-pressed", "true");
    await user.clear(within(add).getByLabelText("Port"));
    await user.type(within(add).getByLabelText("Port"), "443");
    await user.type(within(add).getByLabelText("From"), "203.0.113.0/24, 2001:db8::/32");
    // Your own address is a click, once.
    await user.click(within(add).getByRole("button", { name: "Use my address" }));
    expect(within(add).getByLabelText("From")).toHaveValue("203.0.113.0/24, 2001:db8::/32, 198.51.100.23");
    expect(within(add).queryByRole("button", { name: "Use my address" })).toBeNull();
    await user.click(within(add).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveBeenCalledTimes(1));
    const added = proposed.mock.calls[0]?.[0];
    expect(added?.summary).toBe("Allow 443/tcp on hz-1");
    // allow-443 is taken, so the new rule takes the next name.
    expect(added?.edits[0]?.resource).toMatchObject({ kind: "firewall.rule", scope: "srv_1", name: "allow-443-2" });
    expect(added?.edits[0]?.spec?.kind.value).toMatchObject({
      port: 443,
      sources: ["203.0.113.0/24", "2001:db8::/32", "198.51.100.23"],
    });

    await user.click(within(panel).getByRole("button", { name: "Remove the rule deny-5432" }));
    await waitFor(() => expect(proposed).toHaveBeenCalledTimes(2));
    expect(proposed.mock.calls[1]?.[0]).toMatchObject({
      edits: [{ resource: { kind: "firewall.rule", scope: "srv_1", name: "deny-5432" }, delete: true }],
    });

    await user.click(within(panel).getByRole("switch", { name: "Deny everything else" }));
    await waitFor(() => expect(proposed).toHaveBeenCalledTimes(3));
    expect(proposed.mock.calls[2]?.[0]).toMatchObject({
      summary: "Deny everything else on hz-1",
      edits: [{ resource: { kind: "firewall.policy", scope: "srv_1", name: "default" } }],
    });
  });

  it("lets in the /64 of your IPv6 address, as the database page does, not the address that changes (#800's review, M3)", async () => {
    const user = userEvent.setup();
    await renderFirewall(
      { tools: [ufw] },
      hz1,
      { changes: { proposeChange: vi.fn(() => ({})), watchChange: feed<WatchChangeResponse>().stream } },
      { yourAddress: "2001:db8:5:6:a:b:c:d" },
    );
    await user.click(await screen.findByRole("button", { name: "Add a rule" }));
    const add = await screen.findByRole("dialog", { name: "Add a firewall rule" });
    await user.click(await within(add).findByRole("button", { name: "Use my address" }));
    expect(within(add).getByLabelText("From")).toHaveValue("2001:db8:5:6::/64");
  });

  it("refuses a deny range covering your own IPv6 address before planning", async () => {
    const user = userEvent.setup();
    const proposed = vi.fn((_req: ProposeChangeRequest) => ({}));
    await renderFirewall({}, hz1, { changes: { proposeChange: proposed } }, { yourAddress: "2001:db8:5:6::2" });
    await user.click(await screen.findByRole("button", { name: "Add a rule" }));
    const add = await screen.findByRole("dialog", { name: "Add a firewall rule" });
    await user.selectOptions(within(add).getByLabelText("Action"), "deny");
    await user.type(within(add).getByLabelText("From"), "2001:db8:5:6::/64");
    await user.click(within(add).getByRole("button", { name: "Review plan" }));
    expect(within(add).getByText(/This range covers your current address/)).toBeVisible();
    expect(within(add).queryByRole("button", { name: "Use my address" })).toBeNull();
    expect(proposed).not.toHaveBeenCalled();
  });

  it("refuses internal names and denies covering the viewer in imports, and exports only hand rules", () => {
    const rule = { sources: ["203.0.113.0/24"] };
    expect(() => readRuleFile(JSON.stringify({ version: 1, rules: [{ name: "external-zzz-allow", rule }] }))).toThrow(
      "reserved: external-zzz-allow",
    );
    expect(() =>
      readRuleFile(
        JSON.stringify({ version: 1, rules: [{ name: "blocked", rule: { ...rule, action: FirewallAction.DENY } }] }),
        "203.0.113.7",
      ),
    ).toThrow("own_address: blocked");
    const saved = writeRuleFile([
      create(DockwellFirewallRuleSchema, { name: "external-zzz-allow", rule }),
      create(DockwellFirewallRuleSchema, { name: "office", rule }),
    ]);
    expect(readRuleFile(saved).map(({ name }) => name)).toEqual(["office"]);
  });

  it("refuses a port that isn't one, before planning anything", async () => {
    const user = userEvent.setup();
    const proposed = vi.fn((_req: ProposeChangeRequest) => ({}));
    await renderFirewall({ tools: [ufw] }, hz1, {
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    await user.click(await screen.findByRole("button", { name: "Add a rule" }));
    const add = await screen.findByRole("dialog", { name: "Add a firewall rule" });
    await user.type(within(add).getByLabelText("Port"), "70000");
    await user.click(within(add).getByRole("button", { name: "Review plan" }));
    expect(await within(add).findByText("Name a port from 1 to 65535, such as 443.")).toBeVisible();
    expect(proposed).not.toHaveBeenCalled();
  });

  it("lists what the server holds, with a change that waits for Keep beside it and nothing else to change meanwhile", async () => {
    await renderFirewall({
      tools: [ufw],
      dockwell: {
        rules: [
          { name: "allow-443", rule: { action: FirewallAction.ALLOW, protocol: Protocol.TCP, port: 443 } },
          { name: "deny-5432", rule: { action: FirewallAction.DENY, protocol: Protocol.TCP, port: 5432 } },
          { name: "allow-8443", rule: { action: FirewallAction.ALLOW, protocol: Protocol.TCP, port: 8443 } },
        ],
        waitingChange: "chg_1",
        waitingRules: [
          { name: "allow-443", rule: { action: FirewallAction.ALLOW, protocol: Protocol.TCP, port: 443 } },
          { name: "allow-80", rule: { action: FirewallAction.ALLOW, protocol: Protocol.TCP, port: 80 } },
          {
            name: "deny-5432",
            rule: { action: FirewallAction.DENY, protocol: Protocol.TCP, port: 5432, sources: ["198.51.100.0/24"] },
          },
        ],
        waitingPolicy: { denyEverythingElse: true },
      },
    });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    expect(rowsOf(panel)).toEqual([
      "Allow443/tcpAnywhereNothing listens",
      "Allow80/tcpAnywhereNothing listensWaiting for Keep",
      "Allow8443/tcpAnywhereNothing listensRemoval waiting for Keep",
      "Deny5432/tcp198.51.100.0/24Nothing listensChange waiting for Keep",
    ]);
    expect(within(panel).queryByRole("button", { name: /^Remove the rule/ })).toBeNull();
    expect(within(panel).getByRole("button", { name: "Add a rule" })).toBeDisabled();
    const policy = within(panel).getByRole("switch", { name: "Deny everything else, waiting for Keep" });
    expect(policy).toBeChecked();
    expect(policy).toBeDisabled();
    expect(panel).toHaveTextContent("A change to this firewall waits for you to keep it");
  });

  it("reviews the pending change from Dockwell's rules on a server without ufw", async () => {
    const change = webPlanned();
    const requested: string[] = [];
    const { getServerFirewall } = await renderFirewall({ dockwell: { waitingChange: change.id } }, hz1, {
      changes: {
        getChange: ({ id }) => {
          requested.push(id);
          return { change };
        },
        watchChange: quietWatch,
      },
    });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    await userEvent.click(within(panel).getByRole("button", { name: "Review change" }));
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(requested).toEqual([change.id]);
    const reads = getServerFirewall.mock.calls.length;
    await userEvent.click(within(sheet).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(getServerFirewall).toHaveBeenCalledTimes(reads + 1));
  });

  it("names Dockwell as what filters, with deny everything else on, and says what gets in as the server starts", async () => {
    await renderFirewall({
      published,
      dockwell: { policy: { denyEverythingElse: true } },
      listening: [
        { address: "0.0.0.0", port: 8080, protocol: "tcp", reach: ListenerReach.CLOSED, decidedBy: "Dockwell" },
      ],
    });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    expect(panel).toHaveTextContent(
      "Dockwell has no rules for hz-1, and denies everything else: only connections already open, SSH from the addresses it keeps, and on the control server its own ports, get in.",
    );
    expect(panel).toHaveTextContent("for those seconds, everything they'd drop gets in.");
    expect(await screen.findByRole("region", { name: "Inbound traffic" })).toHaveTextContent(
      "Only Dockwell's rules filter what comes in to hz-1",
    );
    expect(screen.queryByText(/Nothing filters what comes in/)).toBeNull();
    expect(await screen.findByRole("region", { name: "Ports Docker publishes" })).toHaveTextContent(
      "Deny everything else covers these too: only a port Dockwell allows reaches its container.",
    );
  });

  it("says the imported ufw policy loads before networking", async () => {
    await renderFirewall({ dockwell: { policy: { denyEverythingElse: true, ufwEvidence: "verified" } } });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    expect(panel).toHaveTextContent("The imported ufw policy loads before networking at startup.");
    expect(panel).not.toHaveTextContent("until its agent is up");
    expect(panel).not.toHaveTextContent("only connections already open");
  });

  it("says Dockwell turned off ufw after importing its rules", async () => {
    await renderFirewall({
      tools: [{ ...ufw, active: false }],
      dockwell: { policy: { denyEverythingElse: true, ufwEvidence: "verified" } },
    });
    const panel = await screen.findByRole("region", { name: "Inbound traffic" });
    expect(panel).toHaveTextContent("Dockwell took over the ufw rules and turned ufw off.");
    expect(panel).not.toHaveTextContent("it has no ufw");
  });

  it.each([
    { additional: [], coverage: "1 port here, as Docker forwards it first." },
    {
      additional: [{ container: "cache-1", hostIp: "0.0.0.0", hostPort: 6379, protocol: "tcp", containerPort: 6379 }],
      coverage: "2 ports here, as Docker forwards them first.",
    },
  ])("counts forwarded ports under an import ($coverage)", async ({ additional, coverage }) => {
    await renderFirewall({
      published: [...published, ...additional],
      dockwell: { canGuardDockerPorts: true, policy: { denyEverythingElse: true, ufwEvidence: "verified" } },
    });
    const panel = await screen.findByRole("region", { name: "Ports Docker publishes" });
    expect(panel).toHaveTextContent(`The imported ufw policy doesn't cover ${coverage}`);
    expect(panel).not.toHaveTextContent("Deny everything else covers these too");
    expect(within(panel).queryByRole("switch", { name: "Guard Docker ports" })).toBeNull();
  });

  it("says why a server that can't hold Dockwell's firewall offers no rule or policy", async () => {
    await renderFirewall({
      tools: [ufw],
      dockwell: {
        unusable: "this server has no nft, so Dockwell can't write its firewall. Install the nftables package",
      },
    });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    expect(panel).toHaveTextContent(
      "hz-1 can't hold Dockwell's firewall, so no rule or policy can be planned for it: this server has no nft",
    );
    expect(within(panel).queryByRole("button", { name: "Add a rule" })).toBeNull();
    expect(within(panel).queryByRole("switch")).toBeNull();
  });

  it("offers to guard public Docker ports without changing the inbound default", async () => {
    const user = userEvent.setup();
    const proposed = vi.fn((_request: ProposeChangeRequest) => ({}));
    await renderFirewall({ tools: [ufw], published, dockwell: { canGuardDockerPorts: true } }, hz1, {
      changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream },
    });
    const panel = await screen.findByRole("region", { name: "Ports Docker publishes" });
    const guard = within(panel).getByRole("switch", { name: "Guard Docker ports" });
    expect(guard).not.toBeChecked();
    await user.click(guard);
    await waitFor(() => expect(proposed).toHaveBeenCalledTimes(1));
    expect(proposed.mock.calls[0]?.[0]).toMatchObject({
      edits: [
        {
          resource: { kind: "firewall.policy", scope: "srv_1", name: "default" },
          spec: {
            kind: {
              case: "firewallPolicy",
              value: { denyEverythingElse: false, guardDockerPorts: true, guardDockerUdp: false },
            },
          },
        },
      ],
    });
  });

  it("includes forwarded UDP only when you turn it on", async () => {
    const user = userEvent.setup();
    const proposed = vi.fn((_request: ProposeChangeRequest) => ({}));
    await renderFirewall(
      { published, dockwell: { canGuardDockerPorts: true, policy: { guardDockerPorts: true } } },
      hz1,
      { changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream } },
    );
    const guard = await screen.findByRole("switch", { name: "Guard Docker UDP ports" });
    expect(guard).not.toBeChecked();
    await user.click(guard);
    await waitFor(() => expect(proposed).toHaveBeenCalledTimes(1));
    expect(proposed.mock.calls[0]?.[0].edits[0]?.spec?.kind.value).toMatchObject({
      denyEverythingElse: false,
      guardDockerPorts: true,
      guardDockerUdp: true,
    });
  });

  it.each([
    {
      locale: "en",
      phone: false,
      wording: "The control plane and every website on 443/tcp, 8443/tcp stay reachable",
    },
    { locale: "zh-CN", phone: true, wording: "仍可通过 443/tcp, 8443/tcp 访问控制平面及这些端口上的所有网站" },
  ] as const)("shows the agent's proxy exceptions in $locale", async ({ locale, phone, wording }) => {
    if (phone) onPhone();
    await activateLocale(locale);
    await renderFirewall({
      dockwell: {
        rules: [
          {
            name: "deny-address",
            rule: { action: FirewallAction.DENY, sources: ["198.51.100.23/32"] },
            exceptedProxyPorts: [443, 8443],
          },
          {
            name: "deny-udp",
            rule: { action: FirewallAction.DENY, protocol: Protocol.UDP, sources: ["192.0.2.7/32"] },
          },
        ],
      },
    });
    const panel = await screen.findByRole("region", { name: locale === "en" ? "Dockwell's rules" : "Dockwell 的规则" });
    const row = within(panel).getByRole("row", { name: /198\.51\.100\.23/ });
    expect(within(row).getByRole("cell", { name: /198\.51\.100\.23/ })).toHaveTextContent(wording);
    expect(within(panel).queryByRole("link", { name: "Fail2ban" })).not.toBeInTheDocument();
    expect(within(panel).getByRole("row", { name: /192\.0\.2\.7/ })).not.toHaveTextContent("443/tcp");
  });

  it("explains on a phone why a member cannot edit or remove a rule", async () => {
    onPhone();
    await renderFirewall(
      { dockwell: { rules: [{ name: "allow-https", rule: { port: 443, action: FirewallAction.ALLOW } }] } },
      hz1,
      { auth: { getAuthState: () => authState({ user: { ...mira, role: Role.DEVELOPER } }) } },
    );
    await userEvent.click(await screen.findByRole("button", { name: "Actions for allow-https" }));
    for (const name of [/^Edit/, /^Remove/]) {
      const item = screen.getByRole("menuitem", { name });
      expect(item).toHaveAttribute("aria-disabled", "true");
      expect(item).toHaveTextContent("Only an admin or the owner can do this.");
    }
  });

  it("keeps Dockwell's rules on a phone's screen, a rule to a row", async () => {
    onPhone();
    await renderFirewall({
      dockwell: {
        rules: [
          {
            name: "allow-443",
            rule: {
              action: FirewallAction.ALLOW,
              protocol: Protocol.TCP,
              port: 443,
              sources: ["203.0.113.0/24", "198.51.100.0/24", "2001:db8::/32"],
            },
          },
        ],
      },
    });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    expect(rowsOf(panel)).toEqual(["Allow 443/tcp203.0.113.0/24, 198.51.100.0/24, 2001:db8::/32"]);
    await userEvent.click(within(panel).getByRole("button", { name: "Actions for allow-443" }));
    expect(screen.getByRole("menuitem", { name: "Edit" })).toBeVisible();
    expect(screen.getByRole("menuitem", { name: "Remove" })).toBeVisible();
  });

  it.each([
    {
      locale: "en",
      phone: false,
      wording: "Kept-open ports out of date: 443/tcp now, was 443/tcp, 8443/tcp",
      action: "Update the rule deny-address",
    },
    {
      locale: "zh-CN",
      phone: true,
      wording: "保持开放的端口已过时：目前为 443/tcp，原先为 443/tcp, 8443/tcp",
      action: "更新规则 deny-address",
    },
  ] as const)(
    "shows when a rule's kept-open ports are out of date in $locale and plans the update",
    async ({ locale, phone, wording, action }) => {
      if (phone) onPhone();
      await activateLocale(locale);
      const user = userEvent.setup();
      const proposed = vi.fn((_req: ProposeChangeRequest) => ({}));
      await renderFirewall(
        {
          dockwell: {
            rules: [
              {
                name: "deny-address",
                rule: {
                  action: FirewallAction.DENY,
                  protocol: Protocol.UNSPECIFIED,
                  sources: ["198.51.100.23/32"],
                  comment: "Blocked scanner",
                },
                exceptedProxyPorts: [443, 8443],
                exceptedProxyPortsOutOfDate: true,
                currentProxyPorts: [443],
              },
              {
                name: "deny-current",
                rule: {
                  action: FirewallAction.DENY,
                  protocol: Protocol.TCP,
                  sources: ["192.0.2.7/32"],
                },
                exceptedProxyPorts: [443],
                exceptedProxyPortsOutOfDate: false,
                currentProxyPorts: [443],
              },
            ],
          },
        },
        hz1,
        { changes: { proposeChange: proposed, watchChange: feed<WatchChangeResponse>().stream } },
      );
      const panel = await screen.findByRole("region", {
        name: locale === "en" ? "Dockwell's rules" : "Dockwell 的规则",
      });
      const staleRow = within(panel).getByRole("row", { name: /198\.51\.100\.23/ });
      expect(staleRow).toHaveTextContent(wording);
      const currentRow = within(panel).getByRole("row", { name: /192\.0\.2\.7/ });
      expect(currentRow).not.toHaveTextContent(locale === "en" ? "out of date" : "已过时");
      expect(within(currentRow).queryByRole("button", { name: /Update the rule|更新规则/ })).not.toBeInTheDocument();
      await user.click(
        within(currentRow).getByRole("button", {
          name: locale === "en" ? "Actions for deny-current" : "deny-current 的操作",
        }),
      );
      expect(screen.queryByRole("menuitem", { name: /Update the rule|更新规则/ })).not.toBeInTheDocument();
      await user.keyboard("{Escape}");

      const updateButton = within(staleRow).getByRole("button", { name: action });
      if (phone) {
        const comment = within(staleRow).getByText("Blocked scanner");
        expect(comment.compareDocumentPosition(updateButton) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      }
      await user.click(updateButton);
      await waitFor(() => expect(proposed).toHaveBeenCalledTimes(1));
      expect(proposed.mock.calls[0]?.[0].edits[0]).toMatchObject({
        resource: { kind: "firewall.rule", scope: hz1.id, name: "deny-address" },
        spec: {
          kind: {
            case: "firewallRule",
            value: {
              action: FirewallAction.DENY,
              protocol: Protocol.UNSPECIFIED,
              port: 0,
              sources: ["198.51.100.23/32"],
              comment: "Blocked scanner",
            },
          },
        },
      });
    },
  );

  it("hides Update the rule for roles that cannot plan firewall changes on the server", async () => {
    for (const phone of [false, true]) {
      if (phone) onPhone();
      const view = await renderFirewall(
        {
          dockwell: {
            rules: [
              {
                name: "deny-address",
                rule: { action: FirewallAction.DENY, sources: ["198.51.100.23/32"] },
                exceptedProxyPorts: [443, 8443],
                exceptedProxyPortsOutOfDate: true,
                currentProxyPorts: [443],
              },
            ],
          },
        },
        hz1,
        { auth: { getAuthState: () => authState({ user: { ...mira, role: Role.DEVELOPER } }) } },
      );
      const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
      const row = within(panel).getByRole("row", { name: /198\.51\.100\.23/ });
      expect(row).toHaveTextContent("Kept-open ports out of date: 443/tcp now, was 443/tcp, 8443/tcp");
      expect(within(row).queryByRole("button", { name: /Update the rule/ })).not.toBeInTheDocument();
      if (phone) {
        await userEvent.click(within(row).getByRole("button", { name: "Actions for deny-address" }));
        expect(screen.queryByRole("menuitem", { name: /Update the rule/ })).not.toBeInTheDocument();
      }
      view.unmount();
    }
  });

  it("handles empty current or empty recorded kept-open ports", async () => {
    await renderFirewall({
      dockwell: {
        rules: [
          {
            name: "deny-none-now",
            rule: { action: FirewallAction.DENY, sources: ["198.51.100.23/32"] },
            exceptedProxyPorts: [443, 8443],
            exceptedProxyPortsOutOfDate: true,
            currentProxyPorts: [],
          },
          {
            name: "deny-none-before",
            rule: { action: FirewallAction.DENY, sources: ["192.0.2.7/32"] },
            exceptedProxyPorts: [],
            exceptedProxyPortsOutOfDate: true,
            currentProxyPorts: [443],
          },
          {
            name: "deny-rule-fallback",
            rule: { action: FirewallAction.DENY, sources: ["203.0.113.9/32"], exceptedProxyPorts: [443, 8443] },
            exceptedProxyPorts: [],
            exceptedProxyPortsOutOfDate: true,
            currentProxyPorts: [443],
          },
        ],
      },
    });
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    expect(within(panel).getByRole("row", { name: /198\.51\.100\.23/ })).toHaveTextContent(
      "Kept-open ports out of date: none now, was 443/tcp, 8443/tcp",
    );
    expect(within(panel).getByRole("row", { name: /192\.0\.2\.7/ })).toHaveTextContent(
      "Kept-open ports out of date: 443/tcp now, was none",
    );
    expect(within(panel).getByRole("row", { name: /203\.0\.113\.9/ })).toHaveTextContent(
      "Kept-open ports out of date: 443/tcp now, was 443/tcp, 8443/tcp",
    );
  });

  it("explains kept-open proxy ports on control-server address denies and branches the From hint by action (F16)", async () => {
    const user = userEvent.setup();
    const control = aServer({ id: "srv_1", name: "hz-1", controlServer: true });
    await renderFirewall(
      {
        dockwell: {
          rules: [
            {
              name: "deny-stale",
              rule: {
                action: FirewallAction.DENY,
                protocol: Protocol.UNSPECIFIED,
                sources: ["198.51.100.23/32"],
              },
              exceptedProxyPorts: [443, 8443],
              exceptedProxyPortsOutOfDate: true,
              currentProxyPorts: [443],
            },
          ],
        },
      },
      control,
    );
    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    await user.click(within(panel).getByRole("button", { name: "Add a rule" }));
    const sheet = await screen.findByRole("dialog", { name: "Add a firewall rule" });
    const actionSelect = within(sheet).getByRole("combobox", { name: "Action" });
    const portInput = within(sheet).getByRole("textbox", { name: "Port" });
    const protocolSelect = within(sheet).getByRole("combobox", { name: "Protocol" });

    // Entering a port on Allow shows "Empty lets anyone in.", switching to Deny shows "Empty denies everyone."
    await user.type(portInput, "8080");
    expect(sheet).toHaveTextContent("Addresses or ranges, separated by commas. Empty lets anyone in.");
    await user.selectOptions(actionSelect, "deny");
    expect(sheet).toHaveTextContent("Addresses or ranges, separated by commas. Empty denies everyone.");
    expect(sheet).not.toHaveTextContent("Empty lets anyone in.");
    expect(sheet).not.toHaveTextContent("stay reachable from these addresses");

    // Clearing the port on a control-server TCP/all-protocol Deny explains kept-open proxy ports.
    await user.clear(portInput);
    expect(sheet).toHaveTextContent(
      "On the control server, the control plane and websites on its proxy ports stay reachable from these addresses.",
    );
    // UDP-only deny does not keep TCP proxy ports open.
    await user.selectOptions(protocolSelect, "udp");
    expect(sheet).not.toHaveTextContent("stay reachable from these addresses");
    await user.click(within(sheet).getByRole("button", { name: "Cancel" }));

    // Editing a stale address deny explains that saving refreshes kept-open ports.
    await user.click(within(panel).getByRole("button", { name: "Edit the rule deny-stale" }));
    const editSheet = await screen.findByRole("dialog", { name: "Edit the rule deny-stale" });
    expect(editSheet).toHaveTextContent(
      "The control plane and websites on 443/tcp stay reachable. Saving refreshes the kept-open ports.",
    );
  });

  it("offers Keep <port> open beside a closing proxy port warning and prefills RuleSheet in the same change", async () => {
    const user = userEvent.setup();
    const control = aServer({ id: "srv_1", name: "hz-1", controlServer: true });
    const proposed: ProposeChangeRequest[] = [];
    const makeChange = (id: string) =>
      create(ChangeSchema, {
        id,
        summary: "Update kept-open ports for deny-stale on hz-1",
        state: ChangeState.PLANNED,
        plan: {
          fingerprint: "fp_fw_1",
          resources: [
            {
              id: "res_deny",
              resource: { kind: "firewall.rule", scope: "srv_1", name: "deny-stale" },
              action: PlanAction.UPDATE,
            },
          ],
          servers: [
            {
              serverId: "srv_1",
              serverName: "hz-1",
              steps: [
                {
                  resourceId: "res_deny",
                  resource: { kind: "firewall.rule", scope: "srv_1", name: "deny-stale" },
                  action: PlanAction.UPDATE,
                },
              ],
            },
          ],
          notes: [
            create(PlanNoteSchema, {
              reason: "firewall_proxy_ports_closed",
              resource: { kind: "firewall.rule", scope: "srv_1", name: "deny-stale" },
              names: ["8443/tcp", "9443/tcp"],
            }),
          ],
        },
      });
    await renderFirewall(
      {
        dockwell: {
          rules: [
            {
              name: "deny-stale",
              rule: {
                action: FirewallAction.DENY,
                protocol: Protocol.UNSPECIFIED,
                sources: ["198.51.100.23/32", "203.0.113.0/24"],
              },
              exceptedProxyPorts: [443, 8443, 9443],
              exceptedProxyPortsOutOfDate: true,
              currentProxyPorts: [443],
            },
          ],
        },
      },
      control,
      {
        changes: {
          proposeChange: (req) => {
            proposed.push(req);
            return { change: makeChange(`chg_${proposed.length}`) };
          },
          discardChange: () => ({}),
          watchChange: quietWatch,
        },
      },
    );

    const panel = await screen.findByRole("region", { name: "Dockwell's rules" });
    await user.click(within(panel).getByRole("button", { name: "Update the rule deny-stale" }));
    const planSheet = await screen.findByRole("dialog", { name: "Review plan" });
    const risk = planSheet.querySelector(".plan-risk");
    expect(risk).toHaveTextContent("deny-stale no longer keeps 8443/tcp, 9443/tcp open");
    expect(risk).toHaveTextContent("The blocked addresses can't reach 8443/tcp, 9443/tcp.");
    expect(risk).not.toHaveTextContent("Add an allow rule");
    expect(within(planSheet).getByRole("button", { name: "Keep 9443/tcp open" })).toBeVisible();

    await user.click(within(planSheet).getByRole("button", { name: "Keep 8443/tcp open" }));
    const ruleSheet = await screen.findByRole("dialog", { name: "Add a firewall rule" });
    expect(ruleSheet).toHaveTextContent("Planned together with the update to deny-stale.");
    expect(within(ruleSheet).getByRole("combobox", { name: "Action" })).toHaveValue("allow");
    expect(within(ruleSheet).getByRole("textbox", { name: "Port" })).toHaveValue("8443");
    expect(within(ruleSheet).getByRole("combobox", { name: "Protocol" })).toHaveValue("tcp");
    expect(within(ruleSheet).getByRole("textbox", { name: "From" })).toHaveValue("198.51.100.23/32, 203.0.113.0/24");

    await user.click(within(ruleSheet).getByRole("button", { name: "Review plan" }));
    const combinedPlan = await screen.findByRole("dialog", { name: "Review plan" });
    await waitFor(() => expect(proposed).toHaveLength(2));
    expect(proposed[1]?.edits).toHaveLength(2);
    expect(proposed[1]?.edits[0]?.resource?.name).toBe("deny-stale");
    expect(proposed[1]?.edits[1]?.resource?.name).toBe("allow-8443");
    expect(proposed[1]?.edits[1]?.spec?.kind).toEqual({
      case: "firewallRule",
      value: expect.objectContaining({
        action: FirewallAction.ALLOW,
        protocol: Protocol.TCP,
        port: 8443,
        sources: ["198.51.100.23/32", "203.0.113.0/24"],
      }),
    });
    // 8443/tcp is already included in this combined plan, while 9443/tcp still offers its action.
    expect(within(combinedPlan).queryByRole("button", { name: "Keep 8443/tcp open" })).toBeNull();
    expect(within(combinedPlan).getByRole("button", { name: "Keep 9443/tcp open" })).toBeVisible();
  });

  it("opens prefilled RuleSheet as its own plan when arriving with keepPort and keepRule query params", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchServersResponse>();
    watch.push(changed(aServer({ id: "srv_1", name: "hz-1", controlServer: true })), snapshotComplete);
    const proposed: ProposeChangeRequest[] = [];
    renderAt("/servers/srv_1/firewall?keepPort=8443%2Ftcp&keepRule=deny-stale", {
      servers: { watchServers: watch.stream },
      firewall: {
        getServerFirewall: () => ({
          firewall: {
            time: timestampFromDate(new Date()),
            dockwell: {
              rules: [
                {
                  name: "deny-stale",
                  rule: {
                    action: FirewallAction.DENY,
                    protocol: Protocol.UNSPECIFIED,
                    sources: ["203.0.113.40/28"],
                  },
                },
              ],
            },
          },
        }),
      },
      changes: {
        proposeChange: (req) => {
          proposed.push(req);
          return { change: webPlanned() };
        },
        discardChange: () => ({}),
        watchChange: quietWatch,
      },
    });
    const ruleSheet = await screen.findByRole("dialog", { name: "Add a firewall rule" });
    expect(within(ruleSheet).getByRole("combobox", { name: "Action" })).toHaveValue("allow");
    expect(within(ruleSheet).getByRole("textbox", { name: "Port" })).toHaveValue("8443");
    expect(within(ruleSheet).getByRole("combobox", { name: "Protocol" })).toHaveValue("tcp");
    expect(within(ruleSheet).getByRole("textbox", { name: "From" })).toHaveValue("203.0.113.40/28");
    await user.click(within(ruleSheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(proposed).toHaveLength(1));
    expect(proposed[0]?.edits).toHaveLength(1);
    expect(proposed[0]?.edits[0]?.resource?.name).toBe("allow-8443");
  });
});
