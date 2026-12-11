// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService } from "@dockwell/api";
import { Button, Sheet, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { type ComponentType, type ReactNode, useState } from "react";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useHetznerOptions } from "../servers/ProvisionServer";

export function HetznerCard({
  card: Card,
  dnsConnected = false,
  dnsUsingCloudToken = false,
  onConnectDns,
  mayPlanDns,
}: {
  card: ComponentType<{
    icon: "server";
    name: string;
    state: ReactNode;
    text: ReactNode;
    action: ReactNode;
  }>;
  dnsConnected?: boolean;
  dnsUsingCloudToken?: boolean;
  onConnectDns?: (useCloudProject: boolean) => void;
  mayPlanDns?: { off?: string; disabled?: true };
}) {
  const { t } = useLingui();
  const options = useHetznerOptions();
  const may = useMay()(ChangeService.method.planHetznerProject, { install: true });
  const client = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const [editing, setEditing] = useState(false);
  const [token, setToken] = useState("");
  const connected = options.data?.connected;
  const close = () => {
    setToken("");
    setEditing(false);
  };
  const plan = (disconnect: boolean) => {
    const apiToken = disconnect ? "" : token.trim();
    close();
    sheet.open({
      kind: "plan",
      make: () => client.planHetznerProject({ apiToken, disconnect }),
      onClose: () => void options.refetch(),
    });
  };
  return (
    <>
      <Card
        icon="server"
        name="Hetzner Cloud"
        state={connected ? t`Connected` : options.data ? t`Not connected` : undefined}
        text={
          <>
            {t`Provision servers, fleet entry, and DNS`}
            {dnsUsingCloudToken ? <span className="integrations-sub">{t`Token shared with Hetzner DNS`}</span> : null}
          </>
        }
        action={
          <div className="integrations-actions">
            <Button size="sm" onClick={() => setEditing(true)} {...may.off}>
              {connected ? t`Replace token` : t`Connect`}
            </Button>
            {!dnsConnected && onConnectDns ? (
              <Button
                size="sm"
                variant="secondary"
                onClick={() => onConnectDns(Boolean(connected))}
                {...(mayPlanDns ?? {})}
              >
                {connected ? <Trans>Use for DNS</Trans> : <Trans>Connect DNS</Trans>}
              </Button>
            ) : null}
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
          title={t`Connect Hetzner Cloud`}
          onClose={close}
          className="app-sheet"
          footer={
            <Button variant="primary" onClick={() => plan(false)} disabled={!token.trim()}>
              <Trans>Review connection</Trans>
            </Button>
          }
        >
          <TextField
            label={t`Project API token`}
            hint={t`Read & Write, scoped to one Hetzner Cloud project`}
            type="password"
            autoComplete="off"
            value={token}
            onChange={(event) => setToken(event.target.value)}
          />
        </Sheet>
      )}
    </>
  );
}
