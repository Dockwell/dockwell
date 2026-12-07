// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  type BeginAddPasskeyRequest,
  type BeginStepUpRequest,
  type BeginTotpSetupRequest,
  type FinishStepUpRequest,
  PasskeySchema,
  ProviderLinkSchema,
  ProviderLinkState,
  SessionSchema,
  SignInMethod,
  StepUpAction,
  StepUpPolicy,
  TokenSchema,
  TokenScope,
  TotpSchema,
  type UpdateProfileRequest,
} from "@dockwell/api";
import { act, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { browserTimeZone, getDisplayTimeZone } from "../../lib/format";
import { expectAccessible } from "../../test/a11y";
import { authError, authState, creationOptions, mira, requestOptions, stubPasskeys } from "../../test/auth";
import { onPhone, renderAt } from "../../test/render";
import { looksLikeEmail } from "./AccountPanel";
import { groupSecret } from "./TotpPanel";

const minutesAgo = (m: number) => timestampFromDate(new Date(Date.now() - m * 60_000));

const laptop = create(PasskeySchema, {
  id: "pky_1",
  name: "Chrome on macOS",
  rpId: "localhost",
  createTime: timestampFromDate(new Date(2026, 2, 12)),
  lastUsedTime: minutesAgo(5),
  synced: true,
});
const yubikey = create(PasskeySchema, {
  id: "pky_2",
  name: "YubiKey 5C",
  rpId: "panel.acme.dev",
  createTime: timestampFromDate(new Date(2026, 5, 4)),
});

const sessions = [
  create(SessionSchema, {
    id: "ses_1",
    current: true,
    userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/141.0.0.0 Safari/537.36",
    address: "127.0.0.1",
    lastSeenTime: minutesAgo(0),
    rpId: "localhost",
    signInMethod: SignInMethod.PASSKEY,
  }),
  create(SessionSchema, {
    id: "ses_2",
    userAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) Version/18.1 Mobile/15E148 Safari/604.1",
    address: "198.51.100.23",
    lastSeenTime: minutesAgo(120),
    rpId: "panel.acme.dev",
  }),
];

const DAY = 86_400_000;

const deploy = create(TokenSchema, {
  id: "tok_1",
  name: "GitHub Actions deploy",
  hint: "dwt_4f9K…x9Ta",
  scope: TokenScope.READ_WRITE,
  createTime: timestampFromDate(new Date(2026, 7, 12)),
  lastUsedTime: minutesAgo(8),
  lastAddress: "203.0.113.9",
  expireTime: timestampFromDate(new Date(Date.now() + 9 * DAY + 3_600_000)),
});
const grafana = create(TokenSchema, {
  id: "tok_2",
  name: "Grafana",
  hint: "dwt_Ld7w…c08b",
  scope: TokenScope.READ_ONLY,
  createTime: timestampFromDate(new Date(2026, 7, 14)),
});

/** The proof the stand-in control plane gives a step-up for action. */
const proofFor = (action: StepUpAction) => `proof-${action}`;

/**
 * An action a step-up confirms, as the control plane answers it: refused
 * with needs_step_up without a proof, once nothing else refuses it, and
 * done with one.
 */
function confirmed<Req extends { proof: string }, Res>(done: (req: Req) => Res) {
  return vi.fn((req: Req) => {
    if (req.proof === "") throw authError(Code.PermissionDenied, "needs_step_up");
    return done(req);
  });
}

function api(overrides: Record<string, unknown> = {}, tokens: Record<string, unknown> = {}) {
  return {
    auth: {
      getAuthState: () => authState(),
      // A step-up answers with a proof for the action it began with.
      beginStepUp: vi.fn((req: BeginStepUpRequest) => ({
        ceremonyId: `cer-${req.action}`,
        optionsJson: requestOptions,
      })),
      finishStepUp: vi.fn((req: FinishStepUpRequest) => ({ proof: `proof-${req.ceremonyId.slice(4)}` })),
      listPasskeys: vi.fn(() => ({ passkeys: [laptop, yubikey] })),
      listSessions: vi.fn(() => ({ sessions })),
      getTotp: vi.fn(() => ({ totp: create(TotpSchema, { enabled: true, recoveryCodesLeft: 7 }) })),
      getStepUpPolicy: vi.fn(() => ({
        choice: { policy: StepUpPolicy.EACH_TIME, floor: StepUpPolicy.AT_SIGN_IN, effective: StepUpPolicy.EACH_TIME },
      })),
      ...overrides,
    },
    tokens: {
      listTokens: vi.fn(() => ({ tokens: [deploy, grafana] })),
      ...tokens,
    },
  };
}

describe("ProfilePage", () => {
  it("lists passkeys with the address each works on, and sessions", async () => {
    renderAt("/profile", api());
    expect(await screen.findByRole("heading", { level: 1, name: "Profile and security" })).toBeVisible();
    expect(screen.getByText("Mira Chen · mira@acme.dev · signed in with a passkey")).toBeVisible();

    const keys = within(screen.getByRole("region", { name: "Passkeys" }));
    const [first, second] = await keys.findAllByRole("listitem");
    expect(first).toHaveTextContent("Chrome on macOS");
    expect(first).toHaveTextContent("Works here · Added 12 Mar · used 5 min ago · Synced");
    expect(second).toHaveTextContent("Works on panel.acme.dev · Added 4 Jun · never used");

    const list = within(screen.getByRole("region", { name: "Sessions" }));
    const [current, phone] = await list.findAllByRole("listitem");
    expect(current).toHaveTextContent("This browserCurrent");
    expect(current).toHaveTextContent("Chrome on macOS · 127.0.0.1 · localhost · now");
    expect(phone).toHaveTextContent("Safari on iOS · 198.51.100.23 · panel.acme.dev · 2 h ago");
    expect(within(current as HTMLElement).queryByRole("button")).toBeNull();

    expect(screen.getByRole("region", { name: "Authenticator app" })).toHaveTextContent("7 of 10 recovery codes left");
  });

  it("sets the theme, which this browser keeps", async () => {
    const user = userEvent.setup();
    renderAt("/profile", api());
    const preferences = await screen.findByRole("region", { name: "Preferences" });
    expect(within(preferences).getByText("System follows your device")).toBeVisible();
    await user.click(within(preferences).getByRole("radio", { name: "Dark" }));
    expect(within(preferences).getByText("Dark, whatever your device uses")).toBeVisible();
    expect(localStorage.getItem("dockwell.theme")).toBe("dark");
    expect(document.documentElement).toHaveAttribute("data-theme", "dark");
    await user.click(within(preferences).getByRole("radio", { name: "System" }));
    expect(localStorage.getItem("dockwell.theme")).toBeNull();
    expect(document.documentElement).not.toHaveAttribute("data-theme");
  });

  it("sets the language this browser shows the panel in, and leads to where alerts reach you", async () => {
    const user = userEvent.setup();
    renderAt("/profile", api());
    const preferences = await screen.findByRole("region", { name: "Preferences" });
    const language = within(preferences).getByRole("combobox", { name: "Language" });
    expect(language).toHaveValue("");
    await user.selectOptions(language, "zh-CN");
    await waitFor(() => expect(document.documentElement).toHaveAttribute("lang", "zh-CN"));
    expect(localStorage.getItem("dockwell.locale")).toBe("zh-CN");
    await user.selectOptions(within(preferences).getByRole("combobox"), "");
    await waitFor(() => expect(document.documentElement).toHaveAttribute("lang", "en"));
    expect(localStorage.getItem("dockwell.locale")).toBeNull();
    expect(within(preferences).getByRole("link", { name: "Alert channels" })).toHaveAttribute(
      "href",
      "/alerts/channels",
    );
  });

  it("takes who is signed in from the gate, without reading it again", async () => {
    const getAuthState = vi.fn(() => authState());
    renderAt("/profile", api({ getAuthState }));
    await within(await screen.findByRole("region", { name: "Sessions" })).findAllByRole("listitem");
    expect(screen.getByText("Mira Chen · mira@acme.dev · signed in with a passkey")).toBeVisible();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(getAuthState).toHaveBeenCalledOnce();
  });

  it("leaves out how you signed in when the panel doesn't know the way", async () => {
    renderAt("/profile", api({ getAuthState: () => authState({ signInMethod: SignInMethod.UNSPECIFIED }) }));
    expect(await screen.findByText("Mira Chen · mira@acme.dev", { exact: true })).toHaveClass("page-lead");
  });

  it("words times as the server pages do, and keeps them current", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const secondsAgo = (s: number) => timestampFromDate(new Date(Date.now() - s * 1_000));
      renderAt(
        "/profile",
        api({
          listPasskeys: () => ({ passkeys: [create(PasskeySchema, { ...laptop, lastUsedTime: secondsAgo(30) })] }),
          listSessions: () => ({ sessions: [sessions[0], { ...sessions[1], lastSeenTime: secondsAgo(40) }] }),
        }),
      );
      const keys = within(await screen.findByRole("region", { name: "Passkeys" }));
      const [key] = await keys.findAllByRole("listitem");
      expect(key).toHaveTextContent(/used 3\d s ago/);
      const list = within(screen.getByRole("region", { name: "Sessions" }));
      const [, phone] = await list.findAllByRole("listitem");
      expect(phone).toHaveTextContent(/panel\.acme\.dev · 4\d s ago/);

      await act(() => vi.advanceTimersByTimeAsync(60_000));
      expect(key).toHaveTextContent("used 1 min ago");
      expect(phone).toHaveTextContent("panel.acme.dev · 1 min ago");
    } finally {
      vi.useRealTimers();
    }
  });

  it("signs out another session", async () => {
    const revokeSession = vi.fn(() => ({}));
    renderAt("/profile", api({ revokeSession }));
    await userEvent.click(await screen.findByRole("button", { name: "Sign out Safari on iOS" }));
    await waitFor(() =>
      expect(revokeSession).toHaveBeenCalledWith(expect.objectContaining({ id: "ses_2" }), expect.anything()),
    );
  });

  it("signs out everywhere else", async () => {
    const revokeOtherSessions = vi.fn(() => ({ revoked: 1 }));
    renderAt("/profile", api({ revokeOtherSessions }));
    await userEvent.click(await screen.findByRole("button", { name: "Sign out everywhere else" }));
    await waitFor(() => expect(revokeOtherSessions).toHaveBeenCalledOnce());
  });

  it("asks before removing a passkey, and confirms it with one", async () => {
    const passkeys = stubPasskeys();
    const removePasskey = confirmed(() => ({}));
    const calls = api({ removePasskey });
    renderAt("/profile", calls);
    await userEvent.click(await screen.findByRole("button", { name: "Remove YubiKey 5C" }));
    expect(removePasskey).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Remove" }));
    await waitFor(() => expect(removePasskey).toHaveBeenCalledTimes(2));
    expect(calls.auth.beginStepUp).toHaveBeenCalledWith(
      expect.objectContaining({ action: StepUpAction.REMOVE_PASSKEY, target: "pky_2" }),
      expect.anything(),
    );
    expect(passkeys.get).toHaveBeenCalledOnce();
    expect(removePasskey).toHaveBeenLastCalledWith(
      expect.objectContaining({ id: "pky_2", proof: proofFor(StepUpAction.REMOVE_PASSKEY) }),
      expect.anything(),
    );
  });

  it("explains when a passkey is the last way in, without asking for one first", async () => {
    const passkeys = stubPasskeys();
    const removePasskey = vi.fn(() => Promise.reject(authError(Code.FailedPrecondition, "last_way_in")));
    const calls = api({ removePasskey });
    renderAt("/profile", calls);
    await userEvent.click(await screen.findByRole("button", { name: "Remove YubiKey 5C" }));
    await userEvent.click(screen.getByRole("button", { name: "Remove" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("That would leave you no way to sign in.");
    expect(removePasskey).toHaveBeenCalledOnce();
    expect(removePasskey).toHaveBeenCalledWith(expect.objectContaining({ id: "pky_2", proof: "" }), expect.anything());
    expect(calls.auth.beginStepUp).not.toHaveBeenCalled();
    expect(passkeys.get).not.toHaveBeenCalled();
  });

  it("links an account at a provider with a passkey, says one that stopped working, and unlinks one (ADR 0095)", async () => {
    stubPasskeys();
    const assign = vi.fn();
    vi.stubGlobal("location", { ...window.location, assign });
    const beginLinkProvider = confirmed(() => ({ url: "https://auth.example.com/authorize?state=s" }));
    const deleteProviderLink = vi.fn(() => ({}));
    const calls = api({
      getAuthState: () =>
        authState({
          rpId: "panel.example.com",
          domain: "panel.example.com",
          providers: [
            { id: "sip_ours", displayName: "Our Authentik" },
            { id: "sip_okta", displayName: "Okta" },
          ],
        }),
      listProviderLinks: () => ({
        links: [
          create(ProviderLinkSchema, {
            id: "plk_1",
            providerId: "sip_okta",
            providerName: "Okta",
            account: "mira@example.com",
            createTime: minutesAgo(60),
            state: ProviderLinkState.ISSUER_MOVED,
            here: true,
          }),
        ],
      }),
      beginLinkProvider,
      deleteProviderLink,
    });
    renderAt("/profile", calls);
    const panel = await screen.findByRole("region", { name: "Sign-in providers" });
    expect(await within(panel).findByText("Stopped working: Okta moved to another issuer")).toBeInTheDocument();
    // One account at each provider: Okta has one, so only Our Authentik offers Link.
    expect(within(panel).queryByRole("button", { name: "Link Okta" })).toBeNull();
    await userEvent.click(within(panel).getByRole("button", { name: "Link Our Authentik" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://auth.example.com/authorize?state=s"));
    expect(calls.auth.beginStepUp).toHaveBeenCalledWith(
      expect.objectContaining({ action: StepUpAction.LINK_PROVIDER, target: "sip_ours" }),
      expect.anything(),
    );
    expect(beginLinkProvider).toHaveBeenLastCalledWith(
      expect.objectContaining({ provider: "sip_ours", proof: proofFor(StepUpAction.LINK_PROVIDER) }),
      expect.anything(),
    );
    await userEvent.click(within(panel).getByRole("button", { name: "Unlink mira@example.com" }));
    expect(deleteProviderLink).not.toHaveBeenCalled();
    // It began this session, so unlinking signs you out here, which the confirm says.
    expect(panel).toHaveTextContent("This signs you out here");
    await userEvent.click(within(panel).getByRole("button", { name: "Unlink" }));
    await waitFor(() =>
      expect(deleteProviderLink).toHaveBeenCalledWith(expect.objectContaining({ id: "plk_1" }), expect.anything()),
    );
    vi.unstubAllGlobals();
  });

  it("shows no sign-in providers where none signs in and nothing is linked", async () => {
    renderAt("/profile", api({ listProviderLinks: () => ({ links: [] }) }));
    await screen.findByRole("button", { name: "Remove YubiKey 5C" });
    expect(screen.queryByRole("region", { name: "Sign-in providers" })).toBeNull();
  });

  it("adds a passkey for this address", async () => {
    const passkeys = stubPasskeys();
    const finishAddPasskey = vi.fn(() => ({}));
    renderAt(
      "/profile",
      api({ beginAddPasskey: () => ({ ceremonyId: "cer_9", optionsJson: creationOptions }), finishAddPasskey }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Add passkey" }));
    await waitFor(() => expect(finishAddPasskey).toHaveBeenCalledOnce());
    expect(passkeys.create).toHaveBeenCalledOnce();
  });

  it("confirms adding a passkey with one you have, when the control plane asks", async () => {
    const passkeys = stubPasskeys();
    const asked: BeginAddPasskeyRequest[] = [];
    const finishAddPasskey = vi.fn(() => ({}));
    const calls = api({
      beginAddPasskey: (req: BeginAddPasskeyRequest) => {
        asked.push(req);
        if (req.proof === "") throw authError(Code.PermissionDenied, "needs_step_up");
        return { ceremonyId: "cer_9", optionsJson: creationOptions };
      },
      finishAddPasskey,
    });
    renderAt("/profile", calls);
    await userEvent.click(await screen.findByRole("button", { name: "Add passkey" }));
    await waitFor(() => expect(finishAddPasskey).toHaveBeenCalledOnce());
    expect(asked.map((r) => r.proof)).toEqual(["", proofFor(StepUpAction.ADD_PASSKEY)]);
    expect(passkeys.get).toHaveBeenCalledOnce();
    expect(passkeys.create).toHaveBeenCalledOnce();
  });

  it("says to sign in again when no passkey here can confirm adding one", async () => {
    stubPasskeys();
    renderAt(
      "/profile",
      api({
        beginAddPasskey: () => Promise.reject(authError(Code.PermissionDenied, "needs_step_up")),
        beginStepUp: () => Promise.reject(authError(Code.FailedPrecondition, "needs_fresh_sign_in")),
      }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Add passkey" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Sign out, sign in again with a code, a recovery code or a link from dockwell recover, then add it within 10 minutes.",
    );
  });

  it("asks for a passkey on a new address", async () => {
    stubPasskeys();
    renderAt(
      "/profile",
      api({ getAuthState: () => authState({ rpId: "panel.example.com", domain: "panel.example.com" }) }),
    );
    expect(await screen.findByText("No passkey works at panel.example.com yet")).toBeVisible();
    expect(screen.getByRole("button", { name: "Add a passkey for this address" })).toBeEnabled();
  });

  it("adds a passkey here from the note, with a fresh sign-in confirming it", async () => {
    const passkeys = stubPasskeys();
    const finishAddPasskey = vi.fn(() => ({}));
    renderAt(
      "/profile",
      api({
        getAuthState: () => authState({ rpId: "panel.example.com", domain: "panel.example.com" }),
        // Signed in by code just now: adding one needs no passkey here.
        beginAddPasskey: vi.fn(() => ({ ceremonyId: "cer_add", optionsJson: creationOptions })),
        finishAddPasskey,
      }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Add a passkey for this address" }));
    await waitFor(() => expect(finishAddPasskey).toHaveBeenCalled());
    expect(passkeys.create).toHaveBeenCalledOnce();
  });

  it("says what fixes it when adding a passkey here needs a fresh sign-in, and signs out for one", async () => {
    stubPasskeys();
    const signOut = vi.fn(() => ({}));
    renderAt(
      "/profile",
      api({
        getAuthState: () => authState({ rpId: "panel.example.com", domain: "panel.example.com" }),
        beginAddPasskey: () => Promise.reject(authError(Code.FailedPrecondition, "needs_fresh_sign_in")),
        signOut,
      }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Add a passkey for this address" }));
    expect(await screen.findByText("Adding one here takes a sign-in from the last 10 minutes.")).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Sign in again with your code" }));
    await waitFor(() => expect(signOut).toHaveBeenCalled());
  });

  it("warns that code sign-in is locked, and unlocks it", async () => {
    let locked = true;
    const unlockCodeSignIn = vi.fn(() => {
      locked = false;
      return {};
    });
    renderAt(
      "/profile",
      api({
        getTotp: () => ({
          totp: create(TotpSchema, {
            enabled: true,
            recoveryCodesLeft: 10,
            failedAttempts: 10,
            ...(locked ? { lockTime: minutesAgo(3.5) } : {}),
          }),
        }),
        unlockCodeSignIn,
      }),
    );
    const callout = await screen.findByRole("alert");
    expect(callout).toHaveTextContent("Code sign-in is locked");
    expect(callout).toHaveTextContent("Someone entered 10 wrong codes in a row for your account, the last 3 min ago.");
    await userEvent.click(within(callout).getByRole("button", { name: "Unlock" }));
    await waitFor(() => expect(screen.queryByText("Code sign-in is locked")).toBeNull());
    expect(unlockCodeSignIn).toHaveBeenCalledOnce();
  });

  it("says why unlocking failed, and stays locked", async () => {
    const unlockCodeSignIn = vi.fn(() => Promise.reject(new ConnectError("connection refused", Code.Unavailable)));
    renderAt(
      "/profile",
      api({
        getTotp: () => ({
          totp: create(TotpSchema, {
            enabled: true,
            recoveryCodesLeft: 10,
            failedAttempts: 10,
            lockTime: minutesAgo(3),
          }),
        }),
        unlockCodeSignIn,
      }),
    );
    const callout = await screen.findByRole("alert");
    await userEvent.click(within(callout).getByRole("button", { name: "Unlock" }));
    await waitFor(() => expect(callout).toHaveTextContent("Connection refused."));
    expect(callout).toHaveTextContent("Code sign-in is locked");
  });

  it("signs out without emptying the page or asking again on its way out", async () => {
    let signedIn = true;
    const signOut = vi.fn(() => {
      signedIn = false;
      return {};
    });
    const calls = api({ getAuthState: () => authState(signedIn ? {} : { user: undefined }), signOut });
    renderAt("/profile", calls);
    await within(await screen.findByRole("region", { name: "Sessions" })).findAllByRole("listitem");
    const seen = new Set<string>();
    const watch = new MutationObserver(() => {
      if (document.body.textContent?.includes("Loading")) seen.add("loading");
    });
    watch.observe(document.body, { childList: true, subtree: true, characterData: true });
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));

    expect(await screen.findByRole("heading", { level: 1, name: "Sign in to Dockwell" })).toBeVisible();
    await new Promise((resolve) => setTimeout(resolve, 50));
    watch.disconnect();
    expect(seen).toEqual(new Set());
    // Asked once each, and never again without a session, which would only send the gate to check once more.
    expect(calls.auth.listPasskeys).toHaveBeenCalledOnce();
    expect(calls.auth.listSessions).toHaveBeenCalledOnce();
    expect(calls.auth.getTotp).toHaveBeenCalledOnce();
  });

  it("shows nothing from the session before after signing in again", async () => {
    stubPasskeys();
    let signedIn = true;
    let passkeys = [create(PasskeySchema, { id: "pky_0", name: "Old laptop", rpId: "localhost" })];
    const removePasskey = vi.fn(() => {
      signedIn = false;
      return Promise.reject(authError(Code.Unauthenticated, "session_ended"));
    });
    const signInWithCode = vi.fn(() => {
      signedIn = true;
      return {};
    });
    renderAt(
      "/profile",
      api({
        getAuthState: () => authState(signedIn ? {} : { user: undefined }),
        listPasskeys: () => ({ passkeys }),
        removePasskey,
        signInWithCode,
      }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Remove Old laptop" }));
    await userEvent.click(screen.getByRole("button", { name: "Remove" }));
    await screen.findByRole("heading", { level: 1, name: "Sign in to Dockwell" });

    passkeys = [yubikey];
    await userEvent.click(screen.getByRole("button", { name: "Use a code from your authenticator app" }));
    await userEvent.type(screen.getByLabelText("Email"), "mira@acme.dev");
    await userEvent.type(screen.getByLabelText("Code"), "123456");
    const seen = new Set<string>();
    const watch = new MutationObserver(() => {
      if (document.body.textContent?.includes("Old laptop")) seen.add("old passkey");
    });
    watch.observe(document.body, { childList: true, subtree: true, characterData: true });
    await userEvent.click(screen.getByRole("button", { name: "Sign in" }));

    const keys = within(await screen.findByRole("region", { name: "Passkeys" }));
    expect(await keys.findByText("YubiKey 5C")).toBeVisible();
    watch.disconnect();
    expect(seen).toEqual(new Set());
  });

  it("says why signing out failed, and stays signed in", async () => {
    const signOut = vi.fn(() => Promise.reject(new ConnectError("connection refused", Code.Unavailable)));
    renderAt("/profile", api({ signOut }));
    await userEvent.click(await screen.findByRole("button", { name: "Sign out" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Connection refused.");
    expect(screen.getByRole("heading", { level: 1, name: "Profile and security" })).toBeVisible();
  });

  it("sits in the shell, reached from you at the foot of the rail", async () => {
    const { router } = renderAt("/", api());
    await screen.findByRole("heading", { level: 1, name: "Overview" });
    const rail = screen.getByRole("navigation", { name: "Main" });
    await userEvent.click(within(rail).getByRole("link", { name: "Mira Chen Owner" }));

    await waitFor(() => expect(router.state.location.pathname).toBe("/profile"));
    expect(await screen.findByRole("heading", { level: 1, name: "Profile and security" })).toBeVisible();
    expect(within(rail).getByRole("link", { name: "Mira Chen Owner" })).toHaveAttribute("aria-current", "page");
    expect(within(rail).getByRole("link", { name: "Overview" })).not.toHaveAttribute("aria-current");
    expect(screen.getByRole("main")).toContainElement(screen.getByRole("heading", { level: 1 }));
    await waitFor(() => expect(screen.getByRole("main")).toHaveFocus());
    expect(document.title).toBe("Profile and security · Dockwell");
  });

  it("is under More on phones, with a way back to Settings, which it's a section of", async () => {
    onPhone();
    const { router } = renderAt("/more", api());
    await userEvent.click(await screen.findByRole("link", { name: "Profile and security Mira Chen" }));

    await waitFor(() => expect(router.state.location.pathname).toBe("/profile"));
    expect(await screen.findByRole("heading", { level: 1, name: "Profile and security" })).toBeVisible();
    const tabs = screen.getByRole("navigation", { name: "Main" });
    expect(within(tabs).getByRole("link", { name: "More" })).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("link", { name: "Back" })).toHaveAttribute("href", "/settings");
    // Signing out is on More, as the phone mock has it, not in the header.
    expect(screen.queryByRole("button", { name: "Sign out" })).toBeNull();
  });

  it("signs out from More on phones, then asks to sign in", async () => {
    onPhone();
    let signedIn = true;
    const signOut = vi.fn(() => {
      signedIn = false;
      return {};
    });
    const { router } = renderAt(
      "/more",
      api({ getAuthState: () => authState(signedIn ? {} : { user: undefined }), signOut }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Sign out" }));

    expect(await screen.findByRole("heading", { level: 1, name: "Sign in to Dockwell" })).toBeVisible();
    expect(signOut).toHaveBeenCalledOnce();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
    expect(router.state.location.pathname).toBe("/more");
  });

  it("says on More why signing out failed, and stays signed in", async () => {
    onPhone();
    const signOut = vi.fn(() => Promise.reject(new ConnectError("connection refused", Code.Unavailable)));
    renderAt("/more", api({ signOut }));
    await userEvent.click(await screen.findByRole("button", { name: "Sign out" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Connection refused.");
    expect(screen.getByRole("heading", { level: 1, name: "More" })).toBeVisible();
  });

  it("sets up an authenticator app, confirmed with a passkey, and shows the recovery codes once", async () => {
    stubPasskeys();
    const codes = Array.from({ length: 10 }, (_, i) => `7KQ2-M9XD-4TPA-ZR3${i}`);
    const confirmTotpSetup = vi.fn(() => ({ recoveryCodes: codes }));
    const cancelTotpSetup = vi.fn(() => ({}));
    const beginTotpSetup = confirmed((_req: BeginTotpSetupRequest) => ({
      secret: "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
      uri: "otpauth://totp/Dockwell:mira%40acme.dev?secret=JBSWY3DP",
    }));
    renderAt(
      "/profile",
      api({
        getTotp: () => ({ totp: create(TotpSchema, { enabled: false }) }),
        beginTotpSetup,
        confirmTotpSetup,
        cancelTotpSetup,
      }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Set up" }));
    const sheet = await screen.findByRole("dialog", { name: "Set up an authenticator app" });
    expect(await within(sheet).findByRole("img", { name: "QR code for your authenticator app" })).toBeVisible();
    expect(within(sheet).getByText("JBSW Y3DP EHPK 3PXP JBSW Y3DP EHPK 3PXP")).toBeVisible();

    await userEvent.type(within(sheet).getByLabelText("Enter the 6-digit code it shows"), "123\u00a0456");
    await userEvent.click(within(sheet).getByRole("button", { name: "Turn on" }));
    const saved = await screen.findByRole("dialog", { name: "Save your recovery codes" });
    expect(within(saved).getAllByRole("listitem")).toHaveLength(10);
    const download = within(saved).getByRole("link", { name: "Download" });
    expect(download).toHaveAttribute("download", "dockwell-recovery-codes.txt");
    expect(download).toHaveClass("dw-btn", "dw-btn-secondary", "dw-btn-sm");
    expect(confirmTotpSetup).toHaveBeenCalledWith(expect.objectContaining({ code: "123456" }), expect.anything());
    expect(beginTotpSetup.mock.calls.map((c) => c[0].proof)).toEqual(["", proofFor(StepUpAction.SET_UP_CODES)]);
    await userEvent.click(within(saved).getByRole("button", { name: "I saved them" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    // Finished, so there's nothing to forget.
    expect(cancelTotpSetup).not.toHaveBeenCalled();
  });

  it("forgets the new key when you close the setup before finishing it", async () => {
    stubPasskeys();
    const cancelTotpSetup = vi.fn(() => ({}));
    renderAt(
      "/profile",
      api({
        getTotp: () => ({ totp: create(TotpSchema, { enabled: false }) }),
        beginTotpSetup: confirmed(() => ({
          secret: "JBSWY3DPEHPK3PXP",
          uri: "otpauth://totp/Dockwell?secret=JBSWY3DP",
        })),
        cancelTotpSetup,
      }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Set up" }));
    const sheet = await screen.findByRole("dialog", { name: "Set up an authenticator app" });
    expect(cancelTotpSetup).not.toHaveBeenCalled();
    await userEvent.click(within(sheet).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(cancelTotpSetup).toHaveBeenCalledOnce());
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("says when wrong codes ended the setup, and that it takes the passkey again", async () => {
    stubPasskeys();
    renderAt(
      "/profile",
      api({
        getTotp: () => ({ totp: create(TotpSchema, { enabled: false }) }),
        beginTotpSetup: confirmed(() => ({
          secret: "JBSWY3DPEHPK3PXP",
          uri: "otpauth://totp/Dockwell?secret=JBSWY3DP",
        })),
        confirmTotpSetup: () => Promise.reject(authError(Code.FailedPrecondition, "totp_setup_ended")),
        cancelTotpSetup: () => ({}),
      }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Set up" }));
    const sheet = await screen.findByRole("dialog", { name: "Set up an authenticator app" });
    await userEvent.type(within(sheet).getByLabelText("Enter the 6-digit code it shows"), "123456");
    await userEvent.click(within(sheet).getByRole("button", { name: "Turn on" }));
    expect(await within(sheet).findByRole("alert")).toHaveTextContent(
      "That was the last try. 5 wrong codes ended this setup, and its key no longer works.",
    );
  });

  it("confirms turning codes off with a passkey", async () => {
    stubPasskeys();
    const disableTotp = confirmed(() => ({}));
    renderAt("/profile", api({ disableTotp }));
    await userEvent.click(await screen.findByRole("button", { name: "Turn off" }));
    await userEvent.click(screen.getByRole("button", { name: "Turn off and delete codes" }));
    await waitFor(() =>
      expect(disableTotp).toHaveBeenCalledWith(
        expect.objectContaining({ proof: proofFor(StepUpAction.DISABLE_CODES) }),
        expect.anything(),
      ),
    );
  });

  it("copies the recovery codes, says so to screen readers, and is ready to copy again", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      stubPasskeys();
      const writeText = vi.fn(async () => {});
      vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
      const codes = Array.from({ length: 10 }, (_, i) => `7KQ2-M9XD-4TPA-ZR3${i}`);
      const regenerateRecoveryCodes = confirmed(() => ({ recoveryCodes: codes }));
      renderAt("/profile", api({ regenerateRecoveryCodes }));
      await userEvent.click(await screen.findByRole("button", { name: "New recovery codes" }));
      await userEvent.click(await screen.findByRole("button", { name: "Replace codes" }));
      const saved = await screen.findByRole("dialog", { name: "Save your recovery codes" });
      expect(regenerateRecoveryCodes).toHaveBeenCalledWith(
        expect.objectContaining({ proof: proofFor(StepUpAction.REGENERATE_RECOVERY_CODES) }),
        expect.anything(),
      );

      await userEvent.click(within(saved).getByRole("button", { name: "Copy codes" }));
      expect(writeText).toHaveBeenCalledWith(codes.join("\n"));
      expect(within(saved).getByRole("button", { name: "Codes copied" })).toBeVisible();
      const live = saved.querySelector("[aria-live=polite]");
      expect(live).toHaveTextContent("Codes copied");

      await act(() => vi.advanceTimersByTimeAsync(2_000));
      expect(within(saved).getByRole("button", { name: "Copy codes" })).toBeVisible();
      expect(live).toHaveTextContent("");
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps the key you scanned while the sheet is open, whatever the language does", async () => {
    stubPasskeys();
    let made = 0;
    const beginTotpSetup = vi.fn(() => {
      made += 1;
      return { secret: `JBSWY3DPEHPK3PX${made}`, uri: `otpauth://totp/Dockwell:mira%40acme.dev?secret=${made}` };
    });
    renderAt("/profile", api({ getTotp: () => ({ totp: create(TotpSchema, { enabled: false }) }), beginTotpSetup }));
    await userEvent.click(await screen.findByRole("button", { name: "Set up" }));
    const sheet = await screen.findByRole("dialog", { name: "Set up an authenticator app" });
    expect(await within(sheet).findByText("JBSW Y3DP EHPK 3PX1")).toBeVisible();

    await act(() => activateLocale("zh-CN"));
    expect(await screen.findByRole("dialog", { name: "设置身份验证器应用" })).toBeVisible();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(beginTotpSetup).toHaveBeenCalledOnce();
    expect(screen.getByText("JBSW Y3DP EHPK 3PX1")).toBeVisible();
  });

  it("says why the authenticator app's setup couldn't start", async () => {
    stubPasskeys();
    renderAt(
      "/profile",
      api({
        getTotp: () => ({ totp: create(TotpSchema, { enabled: false }) }),
        beginTotpSetup: () => Promise.reject(new ConnectError("connection refused", Code.Unavailable)),
      }),
    );
    await userEvent.click(await screen.findByRole("button", { name: "Set up" }));
    const panel = within(await screen.findByRole("region", { name: "Authenticator app" }));
    expect(await panel.findByRole("alert")).toHaveTextContent("Connection refused.");
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("says how many API tokens act for you, with Manage, and nothing more (#801)", async () => {
    renderAt("/profile", api());
    const panel = within(await screen.findByRole("region", { name: "API tokens" }));
    expect(await panel.findByText("2 act for you · 1 expires within two weeks")).toBeVisible();
    expect(panel.getByRole("link", { name: "Manage" })).toHaveAttribute("href", "/settings/api-tokens");
    expect(panel.queryByRole("link", { name: "Settings, under API tokens" })).toBeNull();
  });

  it("says who you are first, in an Account panel, with the way back in when every other is lost (#801)", async () => {
    renderAt("/profile", api());
    const account = within(await screen.findByRole("region", { name: "Account" }));
    expect(account.getByText("Mira Chen")).toBeVisible();
    expect(await account.findByLabelText("Email")).toHaveValue("mira@acme.dev");
    expect(account.getByLabelText("Name")).toHaveValue("Mira Chen");
    expect(account.getByText(/on the control server/)).toBeVisible();
    expect(account.getByText(/recover$/)).toBeVisible();
    // Nothing changed, nothing to save.
    expect(account.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("saves a new name with no passkey, and shows it at once (#801)", async () => {
    let user = mira;
    const updateProfile = vi.fn((req: UpdateProfileRequest) => {
      user = { ...user, name: req.name ?? user.name };
      return { user };
    });
    const beginStepUp = vi.fn();
    renderAt("/profile", api({ getAuthState: () => authState({ user }), updateProfile, beginStepUp }));
    const account = within(await screen.findByRole("region", { name: "Account" }));
    const name = await account.findByLabelText("Name");
    await userEvent.clear(name);
    await userEvent.type(name, "  Mira   Okafor ");
    await userEvent.click(account.getByRole("button", { name: "Save" }));
    expect(await account.findByText("Saved")).toBeVisible();
    expect(updateProfile).toHaveBeenCalledTimes(1);
    expect(updateProfile.mock.calls[0]?.[0]).toMatchObject({ name: "Mira Okafor", proof: "" });
    expect(updateProfile.mock.calls[0]?.[0].email).toBeUndefined();
    expect(beginStepUp).not.toHaveBeenCalled();
    expect(await account.findByText("Mira Okafor")).toBeVisible();
  });

  it("asks for the passkey for a new email, sent as typed for the server to write (#801's review, L1)", async () => {
    let user = mira;
    const updateProfile = confirmed((req: UpdateProfileRequest) => {
      user = { ...user, email: req.email?.toLowerCase() ?? user.email };
      return { user };
    });
    stubPasskeys();
    const auth = api({ getAuthState: () => authState({ user }), updateProfile });
    renderAt("/profile", auth);
    const account = within(await screen.findByRole("region", { name: "Account" }));
    expect(account.getByText("Your passkey confirms a new one.")).toBeVisible();
    const email = await account.findByLabelText("Email");
    await userEvent.clear(email);
    await userEvent.type(email, "Mira.Chen@Example.com");
    await userEvent.click(account.getByRole("button", { name: "Save" }));
    expect(await account.findByText("Saved")).toBeVisible();
    expect(auth.auth.beginStepUp).toHaveBeenCalledWith(
      expect.objectContaining({ action: StepUpAction.CHANGE_EMAIL, target: "Mira.Chen@Example.com" }),
      expect.anything(),
    );
    expect(updateProfile).toHaveBeenLastCalledWith(
      expect.objectContaining({ email: "Mira.Chen@Example.com", proof: proofFor(StepUpAction.CHANGE_EMAIL) }),
      expect.anything(),
    );
    expect(updateProfile.mock.lastCall?.[0].name).toBeUndefined();
    await waitFor(() => expect(account.getByLabelText("Email")).toHaveValue("mira.chen@example.com"));
  });

  it.each([
    ["member_exists", "Someone else here signs in with this email, so it can't be yours too. Choose another."],
    [
      "email_invited",
      "An open invite is for this email, so it can't be yours yet. Choose another, or ask an admin to revoke the invite in Members.",
    ],
    [
      "email_lookalike",
      "This email reads the same as one someone else here signs in with or is invited as, so it would pass for theirs. Choose another.",
    ],
  ])("says at the field why a new email was refused: %s (#801)", async (reason, words) => {
    const updateProfile = confirmed(() => {
      throw authError(Code.AlreadyExists, reason);
    });
    stubPasskeys();
    renderAt("/profile", api({ updateProfile }));
    const account = within(await screen.findByRole("region", { name: "Account" }));
    const email = await account.findByLabelText("Email");
    await userEvent.clear(email);
    await userEvent.type(email, "lee@example.com");
    await userEvent.click(account.getByRole("button", { name: "Save" }));
    expect(await account.findByText(words)).toBeVisible();
    expect(account.queryByText("Saved")).toBeNull();
    // Typing again clears it, for the next try.
    await userEvent.type(email, "m");
    expect(account.queryByText(words)).toBeNull();
  });

  it("says at the name why it was refused: one that reads as someone else's (#801's review, M1)", async () => {
    const updateProfile = vi.fn(() => {
      throw authError(Code.AlreadyExists, "name_taken");
    });
    renderAt("/profile", api({ updateProfile }));
    const account = within(await screen.findByRole("region", { name: "Account" }));
    const name = await account.findByLabelText("Name");
    await userEvent.clear(name);
    await userEvent.type(name, "Ada Lovelace");
    await userEvent.click(account.getByRole("button", { name: "Save" }));
    const words =
      "Someone else here goes by a name that reads the same, so the two of you would be hard to tell apart. Choose another.";
    expect(await account.findByText(words)).toBeVisible();
    await userEvent.type(name, "x");
    expect(account.queryByText(words)).toBeNull();
  });

  it("won't save an empty name or what isn't an email, and says so at the field (#801)", async () => {
    const updateProfile = vi.fn();
    renderAt("/profile", api({ updateProfile }));
    const account = within(await screen.findByRole("region", { name: "Account" }));
    const name = await account.findByLabelText("Name");
    await userEvent.clear(name);
    await userEvent.tab();
    expect(
      account.getByText("Your name is empty, so it can't be saved. Type the name people here know you by."),
    ).toBeVisible();
    expect(account.getByRole("button", { name: "Save" })).toBeDisabled();
    await userEvent.type(name, "Mira Okafor");
    const email = account.getByLabelText("Email");
    await userEvent.clear(email);
    await userEvent.type(email, "mira at example.com");
    await userEvent.tab();
    expect(
      account.getByText("That isn't an email address, so it can't be saved. Type one such as mira@example.com."),
    ).toBeVisible();
    expect(account.getByRole("button", { name: "Save" })).toBeDisabled();
    expect(updateProfile).not.toHaveBeenCalled();
    expect(looksLikeEmail("mira@example.com")).toBe(true);
    expect(looksLikeEmail("@example.com")).toBe(false);
    expect(looksLikeEmail("mira@")).toBe(false);
  });

  it("says the way back in as the server says it for you (#801's review, M2)", async () => {
    const recoverCommand = "sudo dockwell recover --data-dir /srv/dockwell --user ada@example.com";
    renderAt("/profile", api({ getAuthState: () => authState({ recoverCommand }) }));
    const account = within(await screen.findByRole("region", { name: "Account" }));
    expect(await account.findByText(recoverCommand)).toBeVisible();
  });

  it("offers Add passkey once: the note's, where the note offers it, and the panel's otherwise (#801)", async () => {
    stubPasskeys();
    renderAt("/profile?via=link", api());
    await screen.findByText("You signed in with a one-time link");
    expect(screen.getAllByRole("button", { name: "Add passkey" })).toHaveLength(1);
    expect(
      within(screen.getByRole("region", { name: "Passkeys" })).queryByRole("button", { name: "Add passkey" }),
    ).toBeNull();
  });

  it("groups a secret in fours", () => {
    expect(groupSecret("JBSWY3DPEHPK3PXP")).toBe("JBSW Y3DP EHPK 3PXP");
  });

  it("is accessible", async () => {
    stubPasskeys();
    const { container } = renderAt("/profile", api());
    await screen.findAllByRole("listitem");
    await expectAccessible(container);
  });

  it("lets you search your time zone by city or offset, keeps This browser's first, and saves without a passkey (#834)", async () => {
    const userEventSession = userEvent.setup();
    let user = mira;
    const updateProfile = vi.fn((req: UpdateProfileRequest) => {
      user = { ...user, timeZone: req.timeZone ?? user.timeZone };
      return { user };
    });
    const beginStepUp = vi.fn();
    const { container } = renderAt(
      "/profile",
      api({ getAuthState: () => authState({ user }), updateProfile, beginStepUp }),
    );

    const account = within(await screen.findByRole("region", { name: "Account" }));
    const trigger = await account.findByRole("button", { name: /Time zone/i });
    const browserLabel = browserTimeZone().replaceAll("_", " ");
    expect(trigger).toHaveTextContent("This browser's");
    expect(trigger).toHaveTextContent(browserLabel);

    // Open the picker: "This browser's" is always first with its resolved zone beside it.
    await userEventSession.click(trigger);
    const listbox = account.getByRole("listbox", { name: "Time zones" });
    const options = within(listbox).getAllByRole("option");
    expect(options[0]).toHaveTextContent("This browser's");
    expect(options[0]).toHaveTextContent(browserLabel);
    await expectAccessible(container);

    // Search by offset (+09:00) finds Asia/Tokyo.
    const search = account.getByRole("combobox", { name: "Search time zones by city or offset" });
    await userEventSession.type(search, "+09:00");
    expect(
      within(account.getByRole("listbox", { name: "Time zones" })).getByRole("option", { name: /Asia\/Tokyo/ }),
    ).toBeVisible();

    // Search by city (tokyo) narrows to Asia/Tokyo and selects it with Enter.
    await userEventSession.clear(search);
    await userEventSession.type(search, "tokyo");
    await userEventSession.keyboard("{Enter}");
    expect(trigger).toHaveTextContent("Asia/Tokyo");
    expect(trigger).toHaveTextContent("UTC+09:00");

    // Save changes timeZone without step-up and updates lib/format.ts immediately.
    await userEventSession.click(account.getByRole("button", { name: "Save" }));
    expect(await account.findByText("Saved")).toBeVisible();
    expect(updateProfile).toHaveBeenCalledTimes(1);
    expect(updateProfile.mock.calls[0]?.[0]).toMatchObject({ timeZone: "Asia/Tokyo", proof: "" });
    expect(beginStepUp).not.toHaveBeenCalled();
    expect(getDisplayTimeZone()).toBe("Asia/Tokyo");

    // Clearing back to "This browser's" sends empty string.
    await userEventSession.click(trigger);
    const [browserOpt] = within(account.getByRole("listbox", { name: "Time zones" })).getAllByRole("option");
    expect(browserOpt).toBeDefined();
    if (browserOpt) await userEventSession.click(browserOpt);
    await userEventSession.click(account.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(updateProfile).toHaveBeenCalledTimes(2));
    expect(updateProfile.mock.calls[1]?.[0]).toMatchObject({ timeZone: "", proof: "" });
    expect(getDisplayTimeZone()).toBe("");
  });

  it("keeps theme segmented control options and section head links at 44 px phone tap targets (#1073, G9)", () => {
    const css = readFileSync(resolve(import.meta.dirname, "ProfilePage.css"), "utf8");
    expect(css).not.toMatch(/\.profile-pref\s+\.dw-seg-item\s*\{[^}]*height:\s*var\(--control-sm\)/);
    const settingsCss = readFileSync(resolve(import.meta.dirname, "../settings/Settings.css"), "utf8");
    expect(settingsCss).toMatch(
      /@media\s*\(max-width:\s*639\.98px\)\s*\{\s*\.cp-head-link\s*\{[^}]*min-height:\s*var\(--touch-target\)/,
    );
  });

  it("speaks Simplified Chinese", async () => {
    await activateLocale("zh-CN");
    renderAt("/profile", api());
    expect(await screen.findByRole("heading", { level: 1, name: "个人资料和安全" })).toBeVisible();
    expect(await screen.findByRole("region", { name: "通行密钥" })).toBeVisible();
    const account = within(screen.getByRole("region", { name: "账户" }));
    expect(account.getByRole("button", { name: /时区/ })).toHaveTextContent("此浏览器的时区");
  });
});
