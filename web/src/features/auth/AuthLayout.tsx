// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery } from "@connectrpc/connect-query";
import { SystemService } from "@dockwell/api";
import { Logo } from "@dockwell/ui";
import { Trans } from "@lingui/react/macro";
import type { ReactNode } from "react";

import { useDocumentTitle } from "../../lib/useDocumentTitle";
import { shortVersion } from "../shell/version";
import "./auth.css";
import "./SignInPage.css";

export interface AuthLayoutProps {
  /** Names the browser tab. */
  title: string;
  /** The centred card (usually a section.dw-panel.signin-panel). */
  children: ReactNode;
  /** Optional helper block under the card, such as recovery instructions. */
  after?: ReactNode;
}

/**
 * The shared layout for every authentication screen: sign-in, already-claimed,
 * recovery, invite acceptance and unclaimed (#1073, G7). Centred logo above a
 * centred card on canvas, with the build version at the foot.
 */
export function AuthLayout({ title, children, after }: AuthLayoutProps) {
  const version = useQuery(SystemService.method.getVersion, {});
  useDocumentTitle(title);
  return (
    <div className="signin">
      <main className="signin-main">
        <div className="signin-column">
          <div className="signin-logo">
            <Logo variant="logotype" height={17} title="Dockwell" />
          </div>
          {children}
          {after}
        </div>
      </main>
      {version.data?.build ? (
        <footer className="signin-footer">
          <span>
            {/* As every screen says a build's version, as Sign-In draws "0.9.4", with the whole of it on hover. */}
            <Trans>
              Version <code title={version.data.build.version}>{shortVersion(version.data.build.version)}</code>
            </Trans>
          </span>
        </footer>
      ) : null}
    </div>
  );
}
