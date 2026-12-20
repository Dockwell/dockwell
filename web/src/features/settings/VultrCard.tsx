// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService } from "@dockwell/api";
import { Button, Callout, CopyButton, Icon, Sheet, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { type ComponentType, type ReactNode, useState } from "react";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useCloudAccounts } from "../servers/ProvisionServer";
import { RetireChoice } from "./RetireChoice";
import "./DigitalOceanCard.css";

const NEW_KEY = "https://my.vultr.com/settings/#settingsapi";

/** Vultr on Integrations: creates servers there, with a key its access control lets the control server use (ADR 0146). */
export function VultrCard({
  card: Card,
}: {
  card: ComponentType<{ icon: "server"; name: string; state: ReactNode; text: ReactNode; action: ReactNode }>;
}) {
  const { t } = useLingui();
  const accounts = useCloudAccounts();
  const summary = accounts.data?.providers.find((p) => p.provider === "vultr");
  const connected = summary?.connected ?? false;
  const may = useMay()(ChangeService.method.planCloudProject, { install: true });
  const client = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const [editing, setEditing] = useState(false);
  const [key, setKey] = useState("");
  const [retire, setRetire] = useState(false);
  const close = () => {
    setKey("");
    setRetire(false);
    setEditing(false);
  };
  const plan = (disconnect: boolean) => {
    const apiToken = disconnect ? "" : key.trim();
    const retireOpen = !disconnect && retire;
    close();
    sheet.open({
      kind: "plan",
      make: () => client.planCloudProject({ provider: "vultr", apiToken, disconnect, retireOpen }),
      onClose: () => void accounts.refetch(),
    });
  };
  const addresses = summary?.allowFrom ?? [];
  return (
    <>
      <Card
        icon="server"
        name="Vultr"
        state={connected ? t`Connected` : accounts.data ? t`Not connected` : undefined}
        text={t`Create servers at Vultr`}
        action={
          <div className="integrations-actions">
            <Button size="sm" onClick={() => setEditing(true)} {...may.off}>
              {connected ? t`Replace key` : t`Connect`}
            </Button>
            {connected && (
              <Button size="sm" variant="ghost" onClick={() => plan(true)} {...may.off}>
                <Trans>Disconnect</Trans>
              </Button>
            )}
          </div>
        }
      />
      {editing && (
        <Sheet
          open
          title={connected ? t`Replace the Vultr API key` : t`Connect Vultr`}
          onClose={close}
          className="app-sheet"
          footer={
            <Button variant="primary" onClick={() => plan(false)} disabled={!key.trim() && !(retire && connected)}>
              <Trans>Review connection</Trans>
            </Button>
          }
        >
          <div className="cloud-fields">
            <Callout tone="warning" title={t`Allow only these addresses`}>
              {t`This key reaches the whole Vultr account. Use a user with a policy for compute instances, and allow only these addresses.`}
            </Callout>
            <div className="do-scopes">
              <div className="do-scopes-head">
                <span className="dw-field-label" id="vultr-allow-label">
                  <Trans>API access control</Trans>
                </span>
                {addresses.length > 0 && (
                  <CopyButton
                    text={addresses.join("\n")}
                    label={t`Copy addresses`}
                    copiedLabel={t`Addresses copied`}
                    variant="secondary"
                  />
                )}
                <a href={NEW_KEY} target="_blank" rel="noreferrer" className="dw-btn dw-btn-ghost dw-btn-sm">
                  <Icon name="external" size={14} />
                  <span>
                    <Trans>Make a key</Trans>
                  </span>
                </a>
              </div>
              {addresses.length > 0 ? (
                <ul className="do-scope-list" aria-labelledby="vultr-allow-label">
                  {addresses.map((address) => (
                    <li key={address}>
                      <code>{address}</code>
                    </li>
                  ))}
                </ul>
              ) : (
                <p className="dw-text-caption">{t`The control server's addresses aren't known yet.`}</p>
              )}
            </div>
            <div className="do-scopes">
              <span className="dw-field-label" id="vultr-checks-label">
                <Trans>What the key may do</Trans>
              </span>
              {/* Vultr's keys have no scopes to read, and writes can't be proven without one (ADR 0146). */}
              <ul className="do-scope-list" aria-labelledby="vultr-checks-label">
                {[t`Create servers`, t`Delete servers`, t`Tag servers`].map((what) => (
                  <li key={what}>
                    <span>{what}</span>
                    <span className="settings-meta">{t`Not checked`}</span>
                  </li>
                ))}
              </ul>
            </div>
            {(summary?.needsReview ?? 0) > 0 && <RetireChoice provider="vultr" checked={retire} onChange={setRetire} />}
            <TextField
              label={t`API key`}
              hint={t`A Vultr user's, kept to these addresses`}
              type="password"
              autoComplete="off"
              value={key}
              onChange={(event) => setKey(event.target.value)}
            />
          </div>
        </Sheet>
      )}
    </>
  );
}
