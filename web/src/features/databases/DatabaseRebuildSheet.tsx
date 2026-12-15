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
import { formatBytes } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useShownName } from "../apps/names";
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
  const { t, i18n } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const shownName = useShownName()(db, "database").title;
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

  const fixRebuild = (syncRequested: boolean) => (error: unknown, leave: () => void) => {
    const reason = reasonOf(error);
    const metadata = ConnectError.from(error).metadata;
    if (reason === "failover_disk_full") {
      const freeBytes = metadata.get("Dockwell-Free-Bytes");
      const needBytes = metadata.get("Dockwell-Need-Bytes");
      if (freeBytes && needBytes) {
        const free = formatBytes(BigInt(freeBytes), i18n.locale);
        const need = formatBytes(BigInt(needBytes), i18n.locale);
        return {
          message: t`${label} has ${free} free and the new standby needs about ${need}.`,
          action: (
            <RouterButtonLink to="/servers/$serverId/docker/cleanup" params={{ serverId }} onClick={leave}>
              <Trans>Review Docker cleanup</Trans>
            </RouterButtonLink>
          ),
        };
      }
    }
    if (reason === "failover_disk_unread") {
      return {
        message: t`Dockwell couldn't measure how much room the standby needs. Check Docker on both servers and try again.`,
      };
    }
    if (reason !== "failover_agent_outdated" && reason !== "replica_agent_outdated") {
      return undefined;
    }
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
      fixRefusal: fixRebuild(rearm && choosingSync),
      onDone: refresh,
    });
  };

  const label = serverName || serverId;
  const choosingSync = supportsSync && modeInput === DatabaseFailoverMode.SYNC;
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
      subtitle={shownName}
      onClose={onClose}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" onClick={submit}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <div className="database-failover-sheet">
        <p className="database-line">
          <Trans>Seed a fresh standby on {label} in a new volume.</Trans>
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
                  No committed writes are lost once the standby confirms synchronous replication, but every write waits
                  on it and stalls if it goes down.
                </Trans>
              ) : isCache ? (
                <Trans>
                  The backlog limit covers one sample, and later writes can be lost until the old primary's 30 s lease
                  expires.
                </Trans>
              ) : (
                <Trans>
                  Writes can be lost during replication lag, between samples, and until the old primary's 30 s lease
                  expires.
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
