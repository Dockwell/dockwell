// SPDX-License-Identifier: AGPL-3.0-only

import { useLingui } from "@lingui/react/macro";
import { providerTitle } from "../servers/ProvisionServer";
import "../apps/Apps.css";

/**
 * The way back when an old token can't check what's open at a provider: retire it, saying what may
 * still be billed there (ADR 0146). The plan says the rest, for each.
 */
export function RetireChoice({
  provider,
  checked,
  onChange,
}: {
  provider: string;
  checked: boolean;
  onChange: (checked: boolean) => void;
}) {
  const { t } = useLingui();
  const title = providerTitle(provider);
  return (
    <label className="app-front-choice">
      <input type="checkbox" checked={checked} onChange={(e) => onChange(e.target.checked)} />
      <span className="app-front-text">
        <span className="app-front-name">{t`Retire what Dockwell can't check`}</span>
        <span className="app-front-hint">{t`Servers may still exist and be billed at ${title}`}</span>
      </span>
    </label>
  );
}
