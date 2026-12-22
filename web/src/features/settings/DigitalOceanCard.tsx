// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, CloudCheck_State } from "@dockwell/api";
import { Button, Callout, CopyButton, Icon, Sheet, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { type ComponentType, type ReactNode, useState } from "react";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useCloudAccounts, useCloudCatalog } from "../servers/ProvisionServer";
import { RetireChoice } from "./RetireChoice";
import "./DigitalOceanCard.css";

/** The custom scopes Dockwell asks a DigitalOcean token for, and no others (ADR 0146). */
export const DIGITALOCEAN_SCOPES = [
  "droplet:create",
  "droplet:read",
  "droplet:delete",
  "regions:read",
  "sizes:read",
  "image:read",
  "ssh_key:read",
  "tag:create",
  "tag:read",
  "actions:read",
  "account:read",
  "reserved_ip:create",
  "reserved_ip:read",
  "reserved_ip:update",
  "reserved_ip:delete",
  "byoip_prefix:read",
] as const;

const NEW_TOKEN = "https://cloud.digitalocean.com/account/api/tokens/new";

/** DigitalOcean on Integrations: creates servers there, with a token of the scopes it lists. */
export function DigitalOceanCard({
  card: Card,
}: {
  card: ComponentType<{ icon: "server"; name: string; state: ReactNode; text: ReactNode; action: ReactNode }>;
}) {
  const { t } = useLingui();
  const accounts = useCloudAccounts();
  const summary = accounts.data?.providers.find((p) => p.provider === "digitalocean");
  const connected = summary?.connected ?? false;
  const may = useMay()(ChangeService.method.planCloudProject, { install: true });
  const client = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const [editing, setEditing] = useState(false);
  const [token, setToken] = useState("");
  const [retire, setRetire] = useState(false);
  const close = () => {
    setToken("");
    setRetire(false);
    setEditing(false);
  };
  const plan = (disconnect: boolean) => {
    const apiToken = disconnect ? "" : token.trim();
    const retireOpen = !disconnect && retire;
    close();
    sheet.open({
      kind: "plan",
      make: () => client.planCloudProject({ provider: "digitalocean", apiToken, disconnect, retireOpen }),
      onClose: () => void accounts.refetch(),
    });
  };
  return (
    <>
      <Card
        icon="server"
        name="DigitalOcean Droplets"
        state={connected ? t`Connected` : accounts.data ? t`Not connected` : undefined}
        text={t`Create servers at DigitalOcean`}
        action={
          <div className="integrations-actions">
            <Button size="sm" onClick={() => setEditing(true)} {...may.off}>
              {connected ? t`Replace token` : t`Connect`}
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
        <DigitalOceanSheet
          connected={connected}
          token={token}
          setToken={setToken}
          close={close}
          review={() => plan(false)}
          open={summary?.needsReview ?? 0}
          retire={retire}
          setRetire={setRetire}
        />
      )}
    </>
  );
}

function DigitalOceanSheet({
  connected,
  token,
  setToken,
  close,
  review,
  open,
  retire,
  setRetire,
}: {
  connected: boolean;
  open: number;
  retire: boolean;
  setRetire: (retire: boolean) => void;
  token: string;
  setToken: (token: string) => void;
  close: () => void;
  review: () => void;
}) {
  const { t } = useLingui();
  // What the connected token's reads proved, scope by scope.
  const catalog = useCloudCatalog("digitalocean", connected);
  const states = new Map(catalog.data?.checks.map((c) => [c.scope, c.state]));
  const stateWord = (scope: string) => {
    switch (states.get(scope)) {
      case CloudCheck_State.HAS:
        return t`Checked`;
      case CloudCheck_State.LACKS:
        return t({ message: "Missing", context: "a token's scope" });
      case CloudCheck_State.UNKNOWN:
        return t`Not checked`;
      default:
        return null;
    }
  };
  return (
    <Sheet
      open
      title={connected ? t`Replace the DigitalOcean token` : t`Connect DigitalOcean`}
      onClose={close}
      className="app-sheet"
      footer={
        <Button variant="primary" onClick={review} disabled={!token.trim() && !(retire && connected)}>
          <Trans>Review connection</Trans>
        </Button>
      }
    >
      <div className="cloud-fields">
        <Callout tone="warning" title={t`Use a custom-scoped token`}>
          {t`A full-access token also reaches DigitalOcean DNS, volumes and every other product. Make one with only these scopes.`}
        </Callout>
        <div className="do-scopes">
          <div className="do-scopes-head">
            <span className="dw-field-label" id="do-scopes-label">
              <Trans>Scopes</Trans>
            </span>
            <CopyButton
              text={DIGITALOCEAN_SCOPES.join("\n")}
              label={t`Copy scopes`}
              copiedLabel={t`Scopes copied`}
              variant="secondary"
            />
            <a href={NEW_TOKEN} target="_blank" rel="noreferrer" className="dw-btn dw-btn-ghost dw-btn-sm">
              <Icon name="external" size={14} />
              <span>
                <Trans>Make a token</Trans>
              </span>
            </a>
          </div>
          <ul className="do-scope-list" aria-labelledby="do-scopes-label">
            {DIGITALOCEAN_SCOPES.map((scope) => {
              const word = stateWord(scope);
              return (
                <li key={scope}>
                  <code>{scope}</code>
                  {word && (
                    <span className="settings-meta" data-state={states.get(scope)}>
                      {word}
                    </span>
                  )}
                </li>
              );
            })}
          </ul>
        </div>
        {open > 0 && <RetireChoice provider="digitalocean" checked={retire} onChange={setRetire} />}
        <TextField
          label={t`API token`}
          hint={t`Custom scopes, as listed`}
          type="password"
          autoComplete="off"
          value={token}
          onChange={(event) => setToken(event.target.value)}
        />
      </div>
    </Sheet>
  );
}
