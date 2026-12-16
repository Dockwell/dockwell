// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { HostSshKeysSchema, PlanSchema, StepProgressSchema } from "@dockwell/api";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it } from "vitest";
import { authState } from "../../test/auth";
import { renderWithApi } from "../../test/render";
import { SshKeyDetails, SshProofs } from "./SshKeyDetails";

it("offers the CLI first, names each undo key and quotes a local path in the SSH fallback", async () => {
  const user = userEvent.setup();
  const sshKeys = create(HostSshKeysSchema, {
    restore: true,
    mode: "remove",
    removed: { fingerprint: "old" },
    kept: { fingerprint: "first" },
    alternativeKeys: [{ fingerprint: "other" }],
  });
  const plan = create(PlanSchema, {
    resources: [{ sshKeys }],
    servers: [{ serverId: "srv_a", serverName: "web", steps: [{ sshKeys }] }],
  });
  const waiting = create(StepProgressSchema, {
    serverId: "srv_a",
    sshKeys: { phase: "waiting", command: "ssh -i ~/.ssh/id_ed25519 -- web" },
  });
  renderWithApi(<SshProofs plan={plan} progress={[waiting]} id="chg_a" />, {
    auth: { getAuthState: () => authState() },
  });
  expect(screen.getByText("dockwell servers rotate-ssh-key --change chg_a --prove")).toBeVisible();
  expect(screen.getByRole("button", { name: "Copy Dockwell command" })).toHaveTextContent("Copy");
  expect(screen.getByText("first")).toBeVisible();
  expect(screen.getByText("other")).toBeVisible();
  await user.click(screen.getByText("Use SSH directly on web"));
  await user.type(screen.getByLabelText("Local key path"), "~/Joe's $key");
  expect(screen.getByText("ssh -i \"$HOME\"/'Joe'\\''s $key' -- web")).toBeVisible();
  expect(screen.getByRole("button", { name: "Copy SSH command for web" })).toHaveTextContent("Copy");
});

it.each([
  ["203.0.113.7:54321", "203.0.113.7"],
  ["[2001:db8::7]:54321", "2001:db8::7"],
])("omits the source port from %s and identifies new access", (peer, ip) => {
  const live = create(StepProgressSchema, { sshKeys: { proof: { peer, listener: "10.0.0.5:2222" } } });
  renderWithApi(<SshKeyDetails keys={create(HostSshKeysSchema, { newAccess: true })} live={live} />, {});
  expect(screen.getByText(/New access/)).toBeVisible();
  expect(screen.getByText(`Proven from ${ip} to port 2222. Other addresses aren't checked.`)).toBeVisible();
});

it.each([
  ["committed", "The temporary key remains in authorized_keys with its original expiry."],
  ["permanent", "The new key is permanent and the old key remains."],
])("explains what Release kept at %s", (recoveryPhase, message) => {
  const live = create(StepProgressSchema, { sshKeys: { phase: "released", recoveryPhase } });
  renderWithApi(<SshKeyDetails keys={create(HostSshKeysSchema, { mode: "replace" })} live={live} />, {});
  expect(screen.getByText(message)).toBeVisible();
  expect(screen.queryByText(/expires after 24 hours/)).not.toBeInTheDocument();
});
