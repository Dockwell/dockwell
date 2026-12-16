// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { AuthService, SignInMethod } from "@dockwell/api";
import { Button, Callout } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { useTimeWords } from "../../lib/time";
import { passkeysAvailable } from "../../lib/webauthn";
import { useControlPlaneNow } from "../servers/useFleet";
import { TokensPointer } from "../settings/TokensPointer";
import { Page } from "../shell/Page";
import { AccountPanel } from "./AccountPanel";
import { AddPasskeyHere } from "./AddPasskeyHere";
import { GitHubAccountPanel } from "./GitHubAccountPanel";
import { useAuthError } from "./messages";
import { PasskeysPanel, useAddPasskey } from "./PasskeysPanel";
import { PreferencesPanel } from "./PreferencesPanel";
import { ProviderLinksPanel } from "./ProviderLinksPanel";
import { SessionsPanel } from "./SessionsPanel";
import { StepUpPanel } from "./StepUpPanel";
import { TotpPanel } from "./TotpPanel";
import { useSignedIn } from "./useAuthState";
import { useSignOut } from "./useSignOut";
import "./auth.css";
import "./ProfilePage.css";

/** How this visit arrived, when it needs a word: after a one-time link, or a recovery code. */
export type ProfileVia = "link" | "recovery-code";

/**
 * Your passkeys, authenticator app and sessions, and where your API tokens are, in the shell. Sign out sits
 * with the title on wide screens; on phones it is on the More tab, which
 * this page's header leads back to.
 */
export function ProfilePage({ via }: { via?: ProfileVia }) {
  const { t } = useLingui();
  const auth = useSignedIn();
  const signOut = useSignOut();
  const how = useSignedInWith(auth?.signInMethod ?? SignInMethod.UNSPECIFIED);
  const user = auth?.user;
  const calloutAdds = useCalloutAdds(via, auth?.rpId ?? "");

  return (
    <Page
      width="narrow"
      title={t`Profile and security`}
      lead={user ? [user.name, user.email, how].filter(Boolean).join(" · ") : null}
      phoneSub={user?.email}
      actions={
        <Button size="sm" icon="logout" loading={signOut.busy} onClick={() => void signOut.run()}>
          <Trans>Sign out</Trans>
        </Button>
      }
      back="/settings"
    >
      {signOut.problem ? (
        <p className="profile-error" role="alert">
          {signOut.problem}
        </p>
      ) : null}
      <ProfileCallout via={via} rpId={auth?.rpId ?? ""} />
      {/* Two stacks that each flow on their own, so a short panel leaves no gap beside a tall one.
          Read in order, they're the order on a phone, with Preferences first, where the mock has it. */}
      <div className="profile-grid">
        <div className="profile-stack">
          <AccountPanel />
          <PreferencesPanel />
          {/* One Add passkey on the page: the callout's, where it offers one (#801). */}
          <PasskeysPanel rpId={auth?.rpId ?? ""} addElsewhere={calloutAdds} />
          <ProviderLinksPanel providers={auth?.providers ?? []} />
          <GitHubAccountPanel />
          <StepUpPanel />
        </div>
        <div className="profile-stack">
          <TotpPanel />
          <SessionsPanel />
          <TokensPointer />
        </div>
      </div>
    </Page>
  );
}

/** How this session signed in, after your name and email; empty for a way the panel doesn't know. */
function useSignedInWith(method: SignInMethod): string {
  const { t } = useLingui();
  switch (method) {
    case SignInMethod.CLAIM:
      return t`signed in by claiming this install`;
    case SignInMethod.PASSKEY:
      return t`signed in with a passkey`;
    case SignInMethod.AUTHENTICATOR_CODE:
      return t`signed in with an authenticator code`;
    case SignInMethod.RECOVERY_CODE:
      return t`signed in with a recovery code`;
    case SignInMethod.LINK:
      return t`signed in with a one-time link`;
    case SignInMethod.PROVIDER:
      return t`signed in with a sign-in provider`;
    default:
      return "";
  }
}

/**
 * Whether the callout ProfileCallout shows offers Add passkey, as it reads the same
 * passkeys and authenticator app: then the Passkeys panel doesn't offer it too.
 */
function useCalloutAdds(via: ProfileVia | undefined, rpId: string): boolean {
  const passkeys = useQuery(AuthService.method.listPasskeys, {});
  const totp = useQuery(AuthService.method.getTotp, {});
  if (!passkeys.data || !totp.data || !rpId || !passkeysAvailable()) return false;
  const state = totp.data.totp;
  if (state?.lockTime || via === "recovery-code") return false;
  if (via === "link") return true;
  const usable = passkeys.data.passkeys.filter((p) => !p.suspectedCopy);
  if (!usable.some((p) => p.rpId === rpId)) return true;
  return usable.length + (state?.enabled ? 1 : 0) < 2;
}

/** At most one callout: the most pressing thing to do on this page. */
function ProfileCallout({ via, rpId }: { via?: ProfileVia; rpId: string }) {
  const { t } = useLingui();
  const words = useTimeWords();
  const now = useControlPlaneNow();
  const transport = useTransport();
  const passkeys = useQuery(AuthService.method.listPasskeys, {});
  const totp = useQuery(AuthService.method.getTotp, {});
  const add = useAddPasskey();
  const explain = useAuthError();
  const [unlocking, setUnlocking] = useState(false);
  const [unlockProblem, setUnlockProblem] = useState<string>();
  if (!passkeys.data || !totp.data) return null;
  const state = totp.data.totp;
  const usable = passkeys.data.passkeys.filter((p) => !p.suspectedCopy);
  const here = usable.filter((p) => p.rpId === rpId);
  const canAdd = passkeysAvailable();

  if (state?.lockTime) {
    const unlock = async () => {
      setUnlocking(true);
      setUnlockProblem(undefined);
      try {
        await createClient(AuthService, transport).unlockCodeSignIn({});
        await totp.refetch();
      } catch (err) {
        setUnlockProblem(explain(err));
      } finally {
        setUnlocking(false);
      }
    };
    const count = state.failedAttempts;
    const when = words.ago(timestampDate(state.lockTime), now);
    return (
      <Callout
        tone="critical"
        title={t`Code sign-in is locked`}
        actions={
          <Button size="sm" loading={unlocking} onClick={() => void unlock()}>
            <Trans>Unlock</Trans>
          </Button>
        }
      >
        <Trans>
          Someone entered {count} wrong codes in a row for your account, the last {when}. Unlock code sign-in only if
          that was you. Otherwise someone may know your email; your passkeys and recovery codes still work.
        </Trans>
        {unlockProblem ? <span className="profile-callout-error"> {unlockProblem}</span> : null}
      </Callout>
    );
  }
  const addButton =
    canAdd && rpId ? (
      <Button size="sm" icon="plus" loading={add.busy} onClick={() => void add.run()}>
        <Trans>Add passkey</Trans>
      </Button>
    ) : null;
  if (via === "link") {
    return (
      <Callout tone="info" title={t`You signed in with a one-time link`} actions={addButton}>
        {here.length === 0 ? (
          <Trans>Add a passkey for {rpId} now, so you can sign in here next time without another link.</Trans>
        ) : (
          <Trans>If you lost a passkey, add a new one now, then remove the lost one below.</Trans>
        )}
        {add.problem ? <span className="profile-callout-error"> {add.problem}</span> : null}
      </Callout>
    );
  }
  if (via === "recovery-code" && state) {
    const left = state.recoveryCodesLeft;
    return (
      <Callout tone="warning" title={t`You used a recovery code`}>
        <Trans>
          {left} of 10 are left, and each works once. If you lost your authenticator app, set it up again below, which
          also makes new recovery codes.
        </Trans>
      </Callout>
    );
  }
  if (rpId && here.length === 0) {
    // Passkeys belong to the address they were made on: one for this one, or the way to a fresh sign-in that allows it.
    return <AddPasskeyHere title={t`No passkey works at ${rpId} yet`} />;
  }
  if (usable.length + (state?.enabled ? 1 : 0) < 2) {
    return (
      <Callout tone="info" title={t`Add a second way to sign in`} actions={addButton}>
        {t`Losing the device with your only passkey would lock you out.`}
        {add.problem ? <span className="profile-callout-error"> {add.problem}</span> : null}
      </Callout>
    );
  }
  return null;
}
