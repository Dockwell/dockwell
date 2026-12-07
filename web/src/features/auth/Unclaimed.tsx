// SPDX-License-Identifier: AGPL-3.0-only

import { Trans, useLingui } from "@lingui/react/macro";

import { CopyCommand } from "../system/CopyCommand";
import { AuthLayout } from "./AuthLayout";
import { useClaimCommand } from "./useAuthState";

/** The install has no owner: only a claim link from the server can make one. */
export function Unclaimed({ serverName }: { serverName: string }) {
  const { t } = useLingui();
  const command = useClaimCommand();
  const name = serverName || window.location.hostname;
  return (
    <AuthLayout title={t`No owner yet`}>
      <section className="dw-panel signin-panel" aria-labelledby="unclaimed-title">
        <div className="signin-head">
          <h1 id="unclaimed-title" className="dw-text-title">
            <Trans>{name} has no owner yet</Trans>
          </h1>
          <p>
            <Trans>Claim it with the link the install printed. For a new one, run this on {name}:</Trans>
          </p>
        </div>
        <CopyCommand command={command} />
      </section>
    </AuthLayout>
  );
}
