// SPDX-License-Identifier: AGPL-3.0-only

import type { MeshPathEvidenceTest, ServerMeshReason } from "@dockwell/api";
import { useLingui } from "@lingui/react/macro";

export function useMeshWords() {
  const { t, i18n } = useLingui();
  const path = (kind: string) => {
    switch (kind) {
      case "public_ipv4":
        return t`Public IPv4`;
      case "public_ipv6":
        return t`Public IPv6`;
      case "tailscale":
        return t`Tailscale`;
      case "relay":
        return t`Dockwell relay`;
      default:
        return t`Previously reviewed`;
    }
  };
  const outcome = (status: string) => {
    switch (status) {
      case "passed":
        return t`Answered`;
      case "no_answer":
        return t`No answer`;
      case "no_address":
        return t`No address`;
      case "no_route":
        return t`No route`;
      case "review_required":
        return t`Endpoint review required`;
      case "refused":
        return t`Refused`;
      default:
        return t`Not checked yet`;
    }
  };

  const problem = (reason: ServerMeshReason | undefined, fallback: string) => {
    const server = reason?.server ?? "";
    const port = reason?.port ?? 0;
    switch (reason?.code) {
      case "path_lost":
        return t`The reviewed path is unavailable. Check the upstream UDP firewall or review another endpoint.`;
      case "peer_offline":
        return t`The peer’s agent has no current report.`;
      case "peer_update":
        return t`Update the peer’s agent to test paths.`;
      case "duplicate_key":
        return t`Both servers have the same WireGuard public key. Give each agent its own identity.`;
      case "no_path":
        return t`No tested path works. Check the upstream UDP firewall or review an endpoint override.`;
      case "agent_offline":
        return t`The agent has no current private network report.`;
      case "agent_update":
        return t`Update the agent to test private network paths.`;
      case "key_changed":
        return t`The WireGuard public key changed. Review the mesh plan again.`;
      case "key_missing":
        return t`The peer’s WireGuard key is missing. Review the mesh plan again.`;
      case "route_missing":
        return t`A mesh route is missing. Check for an overlapping route and reconnect the agent.`;
      case "relay_exit_blocked":
        return t`Keeping this pair on the relay so its other pairs stay connected. Update or reconnect the agent on ${server}.`;
      case "relay_move_wait":
        return t`Wait for the next path check before reviewing the relay move. Every pair needs a passing check on the installed address.`;
      case "relay_move_failed":
        return t`This pair is missing WireGuard checks. The group stays on the selected address while the agents check the failure and the old address.`;
      case "relay_update":
        return t`The relay cannot enforce the reviewed pairs. Update the agent on ${server}.`;
      case "relay_handshake":
        return t`The relayed peer has not completed a WireGuard handshake. Check whether UDP ${port} reaches ${server} and both agents are connected.`;
      case "waiting_initiator":
        return t`The initiating peer has not reached this server. Check its outbound route and this server’s UDP endpoint.`;
      case "handshake_pending":
        return t`WireGuard has no handshake yet. Check the peer’s UDP endpoint and upstream firewall.`;
      case "echo_failed":
        return t`WireGuard has a handshake and its inner probe failed. Check the mesh routes and firewall.`;
      case "endpoint_changed":
        return t`WireGuard sees a different endpoint. Check the peer’s detected address and override.`;
      case "waiting_peer":
        return t`Waiting for the agent on ${server} to report private network paths.`;
      case "candidate_review":
        return t`Review the advertised endpoints to let the agents test them.`;
      case "recovery_agent_update":
        return t`Switching on its own needs an updated agent on both servers.`;
      case "recovery_endpoints":
        return t`Switching on its own needs a fixed endpoint at both ends. Review the switch to make it.`;
      case "recovery_exclusive":
        return t`Switching on its own needs an address no other peer uses. Review the switch to make it.`;
      case "recovery_holding":
        return t`Switching on its own needs 10 minutes of passing full-size checks. It waits for them.`;
      case "recovery_rejected":
        return t`This path failed its last proof. Dockwell tries again later, or you can review the switch.`;
      case "recovery_overlap":
        return t`The last switch is still settling. Dockwell checks again when it ends.`;
      default:
        return fallback;
    }
  };
  const evidence = (test: MeshPathEvidenceTest) => {
    const { fromServer, toServer } = test;
    const kind = path(test.kind);
    const state = outcome(test.outcome);
    const ms = new Intl.NumberFormat(i18n.locale, { maximumFractionDigits: 1 }).format(test.rttMicros / 1000);
    const result = test.rttMicros ? t`${state} in ${ms} ms` : state;
    const source = test.observedSource;
    return source
      ? t`${fromServer} to ${toServer} over ${kind} (${result}, source ${source})`
      : t`${fromServer} to ${toServer} over ${kind} (${result})`;
  };
  return { path, outcome, problem, evidence };
}
