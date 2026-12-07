// SPDX-License-Identifier: AGPL-3.0-only

import { Code, ConnectError } from "@connectrpc/connect";
import { describe, expect, it } from "vitest";

import { isRoleRefusal, isSessionEnded, sentence } from "./errors";

const refused = (code: Code, reason?: string) =>
  new ConnectError("refused", code, reason ? new Headers({ "Dockwell-Error": reason }) : undefined);

describe("sentence", () => {
  const said = (message: string) => sentence(new ConnectError(message));

  it("capitalises a sentence, and keeps a name it starts with as it's written", () => {
    expect(said("a route needs a domain")).toBe("A route needs a domain.");
    expect(said("can't reach the server")).toBe("Can't reach the server.");
    expect(said("bad-db-1 runs with read_only")).toBe("bad-db-1 runs with read_only.");
    expect(said("legacy_api is already what the service api runs")).toBe(
      "legacy_api is already what the service api runs.",
    );
    expect(said("shop2 runs a service web already")).toBe("shop2 runs a service web already.");
    expect(said("app.example.com doesn't lead here")).toBe("app.example.com doesn't lead here.");
  });

  it("says a role refusal in the panel's own words, from any call", () => {
    const refusal = refused(Code.PermissionDenied, "needs_role");
    expect(isRoleRefusal(refusal)).toBe(true);
    expect(sentence(refusal)).toBe("Your role doesn't let you do this here. Ask an admin to change your role.");
    expect(isRoleRefusal(refused(Code.PermissionDenied, "needs_session"))).toBe(false);
    expect(isRoleRefusal(new Error("network down"))).toBe(false);
  });

  it("says a call that never reached the control plane in the panel's words", () => {
    const unreachable = "Can't reach the control plane. Check your connection and try again.";
    expect(sentence(new TypeError("Failed to fetch"))).toBe(unreachable);
    expect(sentence(new TypeError("Load failed"))).toBe(unreachable);
    expect(sentence(new TypeError("NetworkError when attempting to fetch resource."))).toBe(unreachable);
    expect(sentence(new ConnectError("Failed to fetch", Code.Unknown))).toBe(unreachable);
    expect(sentence(new ConnectError("", Code.Unavailable))).toBe(unreachable);
  });

  it("keeps the words of any other TypeError, and of a server's own unavailable", () => {
    expect(sentence(new TypeError("Cannot read properties of undefined (reading 'name')"))).toBe(
      "Cannot read properties of undefined (reading 'name').",
    );
    expect(sentence(new TypeError("Failed to construct 'URL': Invalid URL"))).toBe(
      "Failed to construct 'URL': Invalid URL.",
    );
    expect(sentence(new ConnectError("zh-edge isn't connected", Code.Unavailable))).toBe("zh-edge isn't connected.");
  });

  it("words a wrapped ufw restore refusal with its rule, peer and port", () => {
    expect(
      said(
        "can't plan firewall policy: rule home currently allows SSH from 203.0.113.7 on port 22. Restoring ufw would block new SSH connections from 203.0.113.7. Sign in over SSH from an address ufw allows and close the session from 203.0.113.7, then try again",
      ),
    ).toBe(
      "Rule home currently allows SSH from 203.0.113.7 on port 22. Restoring ufw would block new SSH connections from 203.0.113.7. Sign in over SSH from an address ufw allows and close the session from 203.0.113.7, then try again.",
    );
    expect(
      said(
        "rule new-ssh-port currently allows SSH from 10.1.2.3 on port 2222. Restoring ufw would block new SSH connections on port 2222. Move sshd back to a port ufw allows, then try again",
      ),
    ).toContain("Move sshd back to a port ufw allows, then try again.");
    expect(
      said(
        "can't plan firewall policy: rule agents allows control plane traffic on TCP port 7600 that ufw would block",
      ),
    ).toBe(
      "Rule agents allows control plane traffic on TCP port 7600 that ufw would block. Restoring ufw would cut off that access. Move the control plane connection to a route ufw allows, then try again.",
    );
  });

  it("words the IPv6-off restore refusal with the Docker recovery steps", () => {
    expect(
      said(
        "can't plan firewall policy: ufw's IPv6-off mode would erase the IPv6 chains Docker added, so Dockwell cannot restore ufw",
      ),
    ).toContain("Set ip6tables to false in /etc/docker/daemon.json, restart Docker");
  });

  it("names the imported rule that an edit would narrow", () => {
    expect(
      said(
        "this would narrow control plane access on port 8443 from imported ufw rule ufw-002. Keep an allow rule that covers the same addresses",
      ),
    ).toBe(
      "This would narrow control plane access on port 8443 from imported ufw rule ufw-002. Keep an allow rule that covers the same addresses.",
    );
  });
});

describe("isSessionEnded", () => {
  it("is true only when there is no session, or it ended", () => {
    expect(isSessionEnded(refused(Code.Unauthenticated, "session_ended"))).toBe(true);
    expect(isSessionEnded(refused(Code.Unauthenticated, "unauthenticated"))).toBe(true);
    for (const reason of ["code_rejected", "code_reused", "passkey_rejected", "passkey_copied", undefined]) {
      expect(isSessionEnded(refused(Code.Unauthenticated, reason)), reason).toBe(false);
    }
    expect(isSessionEnded(refused(Code.PermissionDenied, "origin"))).toBe(false);
    expect(isSessionEnded(new Error("network down"))).toBe(false);
  });
});
