// SPDX-License-Identifier: AGPL-3.0-only

import { ConnectError, createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  type Database,
  DatabaseEngine,
  DatabaseFailoverMode,
  type DatabaseFailoverStatus,
  DatabaseService,
} from "@dockwell/api";
import { Advanced, Button, SegmentedControl, Sheet, Switch, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useState } from "react";

import { reasonOf } from "../../lib/errors";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink } from "../servers/AgentUpdate";
import { cacheFailover, MiB } from "./failoverLag";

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

  const supportsSync = db.engine === DatabaseEngine.POSTGRESQL || db.engine === DatabaseEngine.UNSPECIFIED;
  const defaultMode =
    supportsSync && (failover?.mode === DatabaseFailoverMode.SYNC || failover?.lastOutcome?.synchronous)
      ? DatabaseFailoverMode.SYNC
      : DatabaseFailoverMode.ASYNC;
  const defaultWait = failover?.waitSeconds || 45;
  const isCache = cacheFailover(db.engine);
  const maxCacheMiB = Number(failover?.cacheBacklogBytes || 16n * BigInt(MiB)) / MiB;
  const defaultLag = isCache ? Number(failover?.maxLagBytes || 4n * BigInt(MiB)) / MiB : failover?.maxLagSeconds || 30;
  const [rearm, setRearm] = useState(true);
  const [modeInput, setModeInput] = useState<DatabaseFailoverMode>(defaultMode);
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [waitInput, setWaitInput] = useState(String(defaultWait));
  const [lagInput, setLagInput] = useState(String(defaultLag));
  const [waitError, setWaitError] = useState<string | undefined>(undefined);
  const [lagError, setLagError] = useState<string | undefined>(undefined);

  useEffect(() => {
    if (!open) return;
    setRearm(true);
    setModeInput(defaultMode);
    setAdvancedOpen(false);
    setWaitInput(String(defaultWait));
    setLagInput(String(defaultLag));
    setWaitError(undefined);
    setLagError(undefined);
  }, [open, defaultMode, defaultWait, defaultLag]);

  const fixOutdated = (syncRequested: boolean) => (error: unknown, leave: () => void) => {
    if (reasonOf(error) !== "failover_agent_outdated" && reasonOf(error) !== "replica_agent_outdated") {
      return undefined;
    }
    const metadata = ConnectError.from(error).metadata;
    const server = metadata.get("Dockwell-Server-Id");
    if (!server) return undefined;
    const name = metadata.get("Dockwell-Server-Name") || server;
    return {
      message: syncRequested
        ? t`${name}'s agent needs an update before synchronous failover can be turned on`
        : t`${name}'s agent needs an update before rebuilding and arming automatic failover`,
      action: <UpgradeAgentLink serverIds={[server]} onClick={leave} />,
    };
  };

  const submit = () => {
    const chosenMode = supportsSync ? modeInput : DatabaseFailoverMode.ASYNC;
    const choosingSync = chosenMode === DatabaseFailoverMode.SYNC;
    let parsedWait = defaultWait;
    let parsedLag = defaultLag;
    if (rearm) {
      parsedWait = Number.parseInt(waitInput.trim(), 10);
      parsedLag = Number(lagInput.trim());
      let bad = false;
      if (!Number.isFinite(parsedWait) || parsedWait < MIN_WAIT_SECONDS || parsedWait > MAX_WAIT_SECONDS) {
        setWaitError(t`Enter a wait time between ${String(MIN_WAIT_SECONDS)} and ${String(MAX_WAIT_SECONDS)} seconds.`);
        bad = true;
      } else {
        setWaitError(undefined);
      }
      if (!choosingSync) {
        if (isCache && (!Number.isFinite(parsedLag) || parsedLag < 1 || parsedLag > maxCacheMiB)) {
          setLagError(t`Enter a max lag between 1 and ${String(maxCacheMiB)} MiB.`);
          bad = true;
        } else if (
          !isCache &&
          (!Number.isInteger(parsedLag) || parsedLag < MIN_LAG_SECONDS || parsedLag > MAX_LAG_SECONDS)
        ) {
          setLagError(t`Enter a max lag between ${String(MIN_LAG_SECONDS)} and ${String(MAX_LAG_SECONDS)} seconds.`);
          bad = true;
        } else {
          setLagError(undefined);
        }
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
          mode: chosenMode,
          waitSeconds: rearm ? parsedWait : 0,
          maxLagSeconds: rearm && !isCache ? (choosingSync ? defaultLag : parsedLag) : 0,
          maxLagBytes: rearm && isCache ? BigInt(Math.round(parsedLag * MiB)) : 0n,
        }),
      fixRefusal: fixOutdated(rearm && choosingSync),
      onDone: refresh,
    });
  };

  const label = serverName || serverId;
  const choosingSync = supportsSync && modeInput === DatabaseFailoverMode.SYNC;
  const parsedLagForCopy = Number.parseInt(lagInput.trim(), 10);
  const boundLossSec =
    (Number.isFinite(parsedLagForCopy) && parsedLagForCopy >= MIN_LAG_SECONDS ? parsedLagForCopy : defaultLag) + 15;
  const defaultsSummary = choosingSync
    ? t`Wait ${waitInput.trim() || String(defaultWait)} s`
    : isCache
      ? t`Wait ${waitInput.trim() || String(defaultWait)} s · Max lag ${lagInput.trim() || String(defaultLag)} MiB`
      : t`Wait ${waitInput.trim() || String(defaultWait)} s · Max lag ${lagInput.trim() || String(defaultLag)} s`;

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
            Seed a fresh standby on {label} into a new volume while keeping the fenced old data volume for 7 days.
          </Trans>
        </p>
        <Switch
          checked={rearm}
          onChange={setRearm}
          label={t`Turn automatic failover back on in this plan`}
          description={t`Automatic failover holds back until the rebuilt standby is streaming. Re-arming requires passkey confirmation.`}
        />
        {rearm ? (
          <>
            {supportsSync ? (
              <div className="database-failover-mode">
                <SegmentedControl
                  label={t`Replication mode`}
                  value={choosingSync ? "sync" : "async"}
                  onChange={(next) => {
                    setModeInput(next === "sync" ? DatabaseFailoverMode.SYNC : DatabaseFailoverMode.ASYNC);
                    setLagError(undefined);
                  }}
                  options={[
                    { value: "async", label: t`Asynchronous` },
                    { value: "sync", label: t`Synchronous` },
                  ]}
                />
              </div>
            ) : null}
            <p className="database-line">
              {choosingSync ? (
                <Trans>
                  No committed writes are lost, but every write waits on the standby and stalls if the standby goes
                  down.
                </Trans>
              ) : isCache ? (
                <Trans>
                  Replication is asynchronous, so recent acknowledged writes that did not reach the replica can be lost.
                </Trans>
              ) : (
                <Trans>
                  Writes stay fast, and failover can lose up to {String(boundLossSec)} s of recent committed writes.
                </Trans>
              )}
            </p>
            <Advanced
              label={choosingSync ? t`Failover timing` : t`Failover timing and lag limits`}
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
                {!choosingSync ? (
                  <TextField
                    label={isCache ? t`Max replication lag (MiB)` : t`Max replication lag (seconds)`}
                    hint={
                      isCache
                        ? t`Between 1 and ${String(maxCacheMiB)} MiB, based on the replication backlog.`
                        : t`Between ${String(MIN_LAG_SECONDS)} and ${String(MAX_LAG_SECONDS)} seconds.`
                    }
                    value={lagInput}
                    inputMode="numeric"
                    error={lagError}
                    onChange={(e) => setLagInput(e.target.value)}
                  />
                ) : null}
              </div>
            </Advanced>
          </>
        ) : null}
      </div>
    </Sheet>
  );
}
