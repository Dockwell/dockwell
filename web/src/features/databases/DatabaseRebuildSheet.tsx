// SPDX-License-Identifier: AGPL-3.0-only

import { ConnectError, createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { type Database, DatabaseFailoverMode, type DatabaseFailoverStatus, DatabaseService } from "@dockwell/api";
import { Advanced, Button, Sheet, Switch, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useState } from "react";

import { reasonOf } from "../../lib/errors";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink } from "../servers/AgentUpdate";

const MIN_WAIT_SECONDS = 45;
const MAX_WAIT_SECONDS = 600;
const MIN_LAG_SECONDS = 5;
const MAX_LAG_SECONDS = 900;

export function DatabaseRebuildSheet({
  open,
  onClose,
  db,
  serverId,
  serverName,
  failover,
  refresh,
}: {
  open: boolean;
  onClose: () => void;
  db: Database;
  serverId: string;
  serverName: string;
  failover: DatabaseFailoverStatus | undefined;
  refresh: () => void;
}) {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const client = createClient(DatabaseService, transport);

  const defaultWait = failover?.waitSeconds || 45;
  const defaultLag = failover?.maxLagSeconds || 30;
  const [rearm, setRearm] = useState(true);
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [waitInput, setWaitInput] = useState(String(defaultWait));
  const [lagInput, setLagInput] = useState(String(defaultLag));
  const [waitError, setWaitError] = useState<string | undefined>(undefined);
  const [lagError, setLagError] = useState<string | undefined>(undefined);

  useEffect(() => {
    if (!open) return;
    setRearm(true);
    setAdvancedOpen(false);
    setWaitInput(String(defaultWait));
    setLagInput(String(defaultLag));
    setWaitError(undefined);
    setLagError(undefined);
  }, [open, defaultWait, defaultLag]);

  const fixOutdated = (error: unknown, leave: () => void) => {
    if (reasonOf(error) !== "failover_agent_outdated" && reasonOf(error) !== "replica_agent_outdated") {
      return undefined;
    }
    const metadata = ConnectError.from(error).metadata;
    const server = metadata.get("Dockwell-Server-Id");
    if (!server) return undefined;
    const name = metadata.get("Dockwell-Server-Name") || server;
    return {
      message: t`${name}'s agent needs an update before rebuilding and arming automatic failover`,
      action: <UpgradeAgentLink serverIds={[server]} onClick={leave} />,
    };
  };

  const submit = () => {
    let parsedWait = defaultWait;
    let parsedLag = defaultLag;
    if (rearm) {
      parsedWait = Number.parseInt(waitInput.trim(), 10);
      parsedLag = Number.parseInt(lagInput.trim(), 10);
      let bad = false;
      if (!Number.isFinite(parsedWait) || parsedWait < MIN_WAIT_SECONDS || parsedWait > MAX_WAIT_SECONDS) {
        setWaitError(t`Enter a wait time between ${String(MIN_WAIT_SECONDS)} and ${String(MAX_WAIT_SECONDS)} seconds.`);
        bad = true;
      } else {
        setWaitError(undefined);
      }
      if (!Number.isFinite(parsedLag) || parsedLag < MIN_LAG_SECONDS || parsedLag > MAX_LAG_SECONDS) {
        setLagError(t`Enter a max lag between ${String(MIN_LAG_SECONDS)} and ${String(MAX_LAG_SECONDS)} seconds.`);
        bad = true;
      } else {
        setLagError(undefined);
      }
      if (bad) {
        setAdvancedOpen(true);
        return;
      }
    }
    onClose();
    sheet.open({
      kind: "plan",
      make: () =>
        client.rebuildDatabaseReplica({
          id: db.id,
          server: serverId,
          rearmFailover: rearm,
          mode: DatabaseFailoverMode.ASYNC,
          waitSeconds: rearm ? parsedWait : 0,
          maxLagSeconds: rearm ? parsedLag : 0,
        }),
      fixRefusal: fixOutdated,
      onDone: refresh,
    });
  };

  const label = serverName || serverId;
  const defaultsSummary = t`Wait ${waitInput.trim() || String(defaultWait)} s · Max lag ${lagInput.trim() || String(defaultLag)} s`;

  return (
    <Sheet
      open={open}
      compact
      title={t`Rebuild ${label} as replica`}
      subtitle={db.resource?.name ?? db.id}
      onClose={onClose}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button onClick={submit}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <div className="database-failover-sheet">
        <p className="database-line">
          <Trans>
            Seed a fresh replica on {label} into a new volume while keeping the fenced old data volume for 7 days.
          </Trans>
        </p>
        <Switch
          checked={rearm}
          onChange={setRearm}
          label={t`Turn automatic failover back on in this plan`}
          description={t`Automatic failover holds back until the rebuilt replica is streaming. Re-arming requires passkey confirmation.`}
        />
        {rearm ? (
          <Advanced
            label={t`Failover timing and lag limits`}
            summary={defaultsSummary}
            open={advancedOpen}
            onOpenChange={setAdvancedOpen}
          >
            <div className="database-failover-fields">
              <TextField
                label={t`Wait before failing over (seconds)`}
                hint={t`Between ${String(MIN_WAIT_SECONDS)} and ${String(MAX_WAIT_SECONDS)} seconds.`}
                value={waitInput}
                inputMode="numeric"
                error={waitError}
                onChange={(e) => setWaitInput(e.target.value)}
              />
              <TextField
                label={t`Max replication lag (seconds)`}
                hint={t`Hold back automatic failover if last reported lag exceeded this limit (${String(MIN_LAG_SECONDS)} to ${String(MAX_LAG_SECONDS)} seconds).`}
                value={lagInput}
                inputMode="numeric"
                error={lagError}
                onChange={(e) => setLagInput(e.target.value)}
              />
            </div>
          </Advanced>
        ) : null}
      </div>
    </Sheet>
  );
}
