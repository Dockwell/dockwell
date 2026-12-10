// SPDX-License-Identifier: AGPL-3.0-only

import { ConnectError, createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { type Database, DatabaseFailoverMode, type DatabaseFailoverStatus, DatabaseService } from "@dockwell/api";
import { Advanced, Button, Sheet, StatusBadge, type StatusBadgeProps, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { reasonOf, sentence } from "../../lib/errors";
import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink } from "../servers/AgentUpdate";
import { useFailoverCountdownSeconds } from "./DatabaseFailoverBanner";

const MIN_WAIT_SECONDS = 45;
const MAX_WAIT_SECONDS = 600;
const MIN_LAG_SECONDS = 5;
const MAX_LAG_SECONDS = 900;

export function DatabaseFailoverRow({
  db,
  failover,
  refresh,
  onAddReplica,
  onPromoteStandby,
  onRebuild,
}: {
  db: Database;
  failover: DatabaseFailoverStatus | undefined;
  refresh: () => void;
  onAddReplica?: () => void;
  onPromoteStandby?: () => void;
  onRebuild?: (serverId: string, serverName: string) => void;
}) {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const may = useMay();
  const where = { environment: db.resource?.scope ?? "" };
  const configure = may(DatabaseService.method.configureDatabaseFailover, where);
  const cancelPerm = may(DatabaseService.method.cancelDatabaseFailover, where);
  const rebuildPerm = may(DatabaseService.method.rebuildDatabaseReplica, where);
  const client = createClient(DatabaseService, transport);

  const [configOpen, setConfigOpen] = useState(false);
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [waitInput, setWaitInput] = useState(String(failover?.waitSeconds || 45));
  const [lagInput, setLagInput] = useState(String(failover?.maxLagSeconds || 30));
  const [waitError, setWaitError] = useState<string | undefined>(undefined);
  const [lagError, setLagError] = useState<string | undefined>(undefined);
  const [cancelling, setCancelling] = useState(false);
  const [cancelError, setCancelError] = useState("");
  const countdownSeconds = useFailoverCountdownSeconds(failover);

  if (!failover || failover.reasonCode === "single_server") return null;
  if (failover.reasonCode === "failover_engine_unsupported" && !failover.enabled) return null;

  const standbyName = failover.standbyServerName || failover.standbyServerId;
  const primaryName = failover.primaryServerName || failover.primaryServerId;
  const blockingName = failover.blockingServerName || failover.blockingServerId;
  const waitSec = failover.waitSeconds || 45;
  const maxLagSec = failover.maxLagSeconds || 30;

  const badgeMap: Record<string, { word: string; status: StatusBadgeProps["status"] }> = {
    off: { word: t`Off`, status: "stopped" },
    armed: { word: t`Armed`, status: "healthy" },
    paused: { word: t`Paused`, status: "degraded" },
    degraded: { word: t`Degraded`, status: "degraded" },
    counting_down: { word: t`Counting down`, status: "deploying" },
    promoting: { word: t`Promoting`, status: "deploying" },
    failed_over: { word: t`Failed over`, status: "degraded" },
  };
  const badge = badgeMap[failover.state] ?? { word: t`Off`, status: "stopped" };

  const openConfigSheet = () => {
    setWaitInput(String(waitSec));
    setLagInput(String(maxLagSec));
    setWaitError(undefined);
    setLagError(undefined);
    setAdvancedOpen(false);
    setConfigOpen(true);
  };

  const fixOutdated = (error: unknown, leave: () => void) => {
    if (reasonOf(error) !== "failover_agent_outdated") return undefined;
    const metadata = ConnectError.from(error).metadata;
    const server = metadata.get("Dockwell-Server-Id");
    if (!server) return undefined;
    const name = metadata.get("Dockwell-Server-Name") || server;
    return {
      message: t`${name}'s agent needs an update before automatic failover can be armed`,
      action: <UpgradeAgentLink serverIds={[server]} onClick={leave} />,
    };
  };

  const submitConfig = () => {
    const parsedWait = Number.parseInt(waitInput.trim(), 10);
    const parsedLag = Number.parseInt(lagInput.trim(), 10);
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
    setConfigOpen(false);
    sheet.open({
      kind: "plan",
      make: () =>
        client.configureDatabaseFailover({
          id: db.id,
          enabled: true,
          mode: DatabaseFailoverMode.ASYNC,
          waitSeconds: parsedWait,
          maxLagSeconds: parsedLag,
        }),
      fixRefusal: fixOutdated,
      onDone: refresh,
    });
  };

  const openDisablePlan = () => {
    sheet.open({
      kind: "plan",
      make: () => client.configureDatabaseFailover({ id: db.id, enabled: false }),
      onDone: refresh,
    });
  };

  const cancelFailover = async () => {
    setCancelling(true);
    setCancelError("");
    try {
      await client.cancelDatabaseFailover({ id: db.id });
      refresh();
    } catch (error) {
      setCancelError(sentence(error));
    } finally {
      setCancelling(false);
    }
  };

  const leaseSummary = () => {
    if (!failover.leaseValid) return t`Lease renewing`;
    if (failover.leaseRenewedBy === "standby") return t`Lease valid via standby`;
    return t`Lease valid`;
  };

  const detailLine = () => {
    if (failover.state === "counting_down") {
      return t`${primaryName} is unreachable · Failing over to ${standbyName} in ${String(countdownSeconds)} s`;
    }
    if (failover.state === "promoting") {
      return t`Promoting ${standbyName} and updating linked apps.`;
    }
    if (failover.state === "armed") {
      const lease = leaseSummary();
      return t`Fails over to ${standbyName} after ${String(waitSec)} s · Async, max ${String(maxLagSec)} s lag · ${lease}`;
    }
    if (failover.state === "paused") {
      switch (failover.reasonCode) {
        case "failover_primary_locally_fenced":
          return blockingName
            ? t`${blockingName} was stopped and locally disarmed, so automatic failover is paused.`
            : t`The primary was stopped and locally disarmed, so automatic failover is paused.`;
        case "failover_restore_mismatch":
          return blockingName
            ? t`${blockingName} already moved ahead of this backup, so automatic failover is suspended.`
            : t`A database server already moved ahead of this backup, so automatic failover is suspended.`;
        case "failover_agent_outdated":
          return blockingName
            ? t`${blockingName}'s agent needs an update to hold failover write leases.`
            : t`An agent needs an update to hold failover write leases.`;
        case "failover_primary_cordoned":
          return t`Paused while ${primaryName} is cordoned.`;
        case "failover_primary_maintenance":
          return t`Paused during maintenance on ${primaryName}.`;
        case "failover_post_maintenance_grace":
          return t`Waiting after maintenance on ${primaryName} before resuming automatic failover.`;
        case "failover_reboot_failed":
          return t`Paused after a failed reboot on ${primaryName}.`;
        case "failover_change_applying":
          return t`Paused while another change is applying.`;
        case "failover_cancelled":
          return t`Failover cancelled for this outage on ${primaryName}. Resumes once ${primaryName} reconnects.`;
        case "failover_primary_renewing_via_standby":
          return t`${primaryName} cannot reach the control server but is still renewing its write lease with ${standbyName}.`;
        case "failover_startup_hold":
          return t`Waiting for servers to reconnect after the control server started.`;
        case "failover_desired_stopped":
          return t`Paused while ${db.resource?.name ?? db.id} is intentionally stopped.`;
        default:
          return failover.reason || t`Automatic failover is paused.`;
      }
    }
    if (failover.state === "degraded") {
      if (failover.reasonCode === "failover_standby_offline" && standbyName) {
        return t`Standby ${standbyName} is unreachable, so automatic failover cannot run until it reconnects.`;
      }
      return failover.reason || t`Automatic failover is degraded.`;
    }
    if (failover.state === "failed_over") {
      const toName = failover.lastOutcome?.toServerName || primaryName;
      return t`Failed over to ${toName}. Rebuild a standby to arm failover again.`;
    }
    if (failover.canEnable) {
      return t`Promote ${standbyName} automatically if ${primaryName} goes offline.`;
    }
    switch (failover.reasonCode) {
      case "failover_primary_removed":
        return t`The primary's server was removed.`;
      case "failover_primary_locally_fenced":
        return blockingName
          ? t`${blockingName} is stopped and fenced. Promote the replica to restore the database.`
          : t`The primary is stopped and fenced. Promote the replica to restore the database.`;
      case "failover_needs_three_servers":
        return t`Needs 3 servers: control server, primary and standby on separate servers.`;
      case "failover_needs_standby":
        return t`Add a streaming standby on a separate server first.`;
      case "failover_single_standby":
        return t`Remove an extra replica above so one streaming standby remains.`;
      case "failover_agent_outdated":
        return t`${blockingName}'s agent needs an update to hold failover write leases.`;
      case "failover_not_streaming":
        return standbyName
          ? t`Wait for ${standbyName} to finish seeding and stream from the primary.`
          : t`Wait for the standby to start streaming from the primary.`;
      case "failover_relayed_through_control":
        return t`The primary and standby tunnel runs through the control server. Give them a direct path on Servers.`;
      case "mesh_off":
        return t`Turn on the private network before enabling automatic failover.`;
      default:
        return failover.reason || t`Automatic failover is unavailable.`;
    }
  };

  const renderActions = () => {
    if (failover.state === "counting_down") {
      return failover.canCancel && cancelPerm.allowed ? (
        <Button size="sm" variant="secondary" loading={cancelling} onClick={() => void cancelFailover()}>
          <Trans>Cancel failover</Trans>
        </Button>
      ) : null;
    }
    if (failover.state === "promoting") {
      return failover.activeChangeId ? (
        <RouterButtonLink
          to="/changes/$changeId"
          params={{ changeId: failover.activeChangeId }}
          size="sm"
          variant="secondary"
        >
          <Trans>Open change</Trans>
        </RouterButtonLink>
      ) : null;
    }
    if (failover.state === "failed_over") {
      const rebuildId = failover.rebuildServerId || failover.lastOutcome?.fromServerId || "";
      const rebuildName = failover.rebuildServerName || failover.lastOutcome?.fromServerName || rebuildId;
      const changeId = failover.lastOutcome?.changeId || "";
      return (
        <div className="database-replica-actions">
          {failover.canRebuild && rebuildId && rebuildPerm.allowed && onRebuild ? (
            <Button size="sm" variant="secondary" onClick={() => onRebuild(rebuildId, rebuildName)}>
              {t`Rebuild ${rebuildName} as replica`}
            </Button>
          ) : rebuildId ? (
            <RouterButtonLink to="/servers/$serverId" params={{ serverId: rebuildId }} size="sm" variant="secondary">
              {t`Open ${rebuildName}`}
            </RouterButtonLink>
          ) : null}
          {changeId ? (
            <RouterButtonLink to="/changes/$changeId" params={{ changeId }} size="sm" variant="ghost">
              <Trans>Open change</Trans>
            </RouterButtonLink>
          ) : null}
        </div>
      );
    }
    if (failover.reasonCode === "failover_agent_outdated" && failover.blockingServerId) {
      return (
        <div className="database-replica-actions">
          <UpgradeAgentLink serverIds={[failover.blockingServerId]} />
          {failover.enabled && configure.allowed ? (
            <Button size="sm" variant="ghost" onClick={openDisablePlan}>
              <Trans>Turn off</Trans>
            </Button>
          ) : null}
        </div>
      );
    }
    if (failover.reasonCode === "failover_kernel_unsupported" && failover.enabled && configure.allowed) {
      return (
        <div className="database-replica-actions">
          {failover.blockingServerId ? (
            <RouterButtonLink
              to="/servers/$serverId"
              params={{ serverId: failover.blockingServerId }}
              size="sm"
              variant="secondary"
            >
              {t`Open ${blockingName}`}
            </RouterButtonLink>
          ) : null}
          <Button size="sm" variant="ghost" onClick={openDisablePlan}>
            <Trans>Turn off</Trans>
          </Button>
        </div>
      );
    }
    if (
      failover.reasonCode === "failover_restore_mismatch" ||
      failover.reasonCode === "failover_primary_locally_fenced"
    ) {
      return (
        <div className="database-replica-actions">
          {onPromoteStandby ? (
            <Button size="sm" variant="secondary" onClick={onPromoteStandby}>
              <Trans>Promote replica</Trans>
            </Button>
          ) : null}
          {failover.blockingServerId ? (
            <RouterButtonLink
              to="/servers/$serverId"
              params={{ serverId: failover.blockingServerId }}
              size="sm"
              variant={onPromoteStandby ? "ghost" : "secondary"}
            >
              {t`Open ${blockingName}`}
            </RouterButtonLink>
          ) : null}
          {failover.enabled && configure.allowed ? (
            <Button size="sm" variant="ghost" onClick={openDisablePlan}>
              <Trans>Turn off</Trans>
            </Button>
          ) : null}
        </div>
      );
    }
    if (failover.state === "paused" && failover.blockingChangeId) {
      return (
        <div className="database-replica-actions">
          <RouterButtonLink
            to="/changes/$changeId"
            params={{ changeId: failover.blockingChangeId }}
            size="sm"
            variant="secondary"
          >
            <Trans>Open change</Trans>
          </RouterButtonLink>
          {configure.allowed ? (
            <Button size="sm" variant="ghost" onClick={openDisablePlan}>
              <Trans>Turn off</Trans>
            </Button>
          ) : null}
        </div>
      );
    }
    if (
      failover.state === "paused" &&
      (failover.reasonCode === "failover_primary_cordoned" ||
        failover.reasonCode === "failover_primary_renewing_via_standby") &&
      failover.primaryServerId
    ) {
      return (
        <div className="database-replica-actions">
          <RouterButtonLink
            to="/servers/$serverId"
            params={{ serverId: failover.primaryServerId }}
            size="sm"
            variant="secondary"
          >
            {t`Open ${primaryName}`}
          </RouterButtonLink>
          {configure.allowed ? (
            <Button size="sm" variant="ghost" onClick={openDisablePlan}>
              <Trans>Turn off</Trans>
            </Button>
          ) : null}
        </div>
      );
    }
    if (
      failover.state === "degraded" &&
      failover.reasonCode === "failover_standby_offline" &&
      failover.standbyServerId
    ) {
      return (
        <div className="database-replica-actions">
          <RouterButtonLink
            to="/servers/$serverId"
            params={{ serverId: failover.standbyServerId }}
            size="sm"
            variant="secondary"
          >
            {t`Open ${standbyName}`}
          </RouterButtonLink>
          {configure.allowed ? (
            <Button size="sm" variant="ghost" onClick={openDisablePlan}>
              <Trans>Turn off</Trans>
            </Button>
          ) : null}
        </div>
      );
    }
    if (failover.enabled && configure.allowed) {
      return (
        <div className="database-replica-actions">
          <Button size="sm" variant="secondary" onClick={openConfigSheet}>
            <Trans>Settings</Trans>
          </Button>
          <Button size="sm" variant="ghost" onClick={openDisablePlan}>
            <Trans>Turn off</Trans>
          </Button>
        </div>
      );
    }
    if (!failover.enabled) {
      if (failover.canEnable && configure.allowed) {
        return (
          <Button size="sm" variant="secondary" onClick={openConfigSheet}>
            <Trans>Turn on automatic failover</Trans>
          </Button>
        );
      }
      if (failover.reasonCode === "failover_needs_three_servers") {
        return (
          <RouterButtonLink to="/servers" size="sm" variant="secondary">
            <Trans>Open servers</Trans>
          </RouterButtonLink>
        );
      }
      if (failover.reasonCode === "failover_needs_standby") {
        if (onAddReplica) {
          return (
            <Button size="sm" variant="secondary" onClick={onAddReplica}>
              <Trans>Add a replica</Trans>
            </Button>
          );
        }
        return (
          <RouterButtonLink to="/servers" size="sm" variant="secondary">
            <Trans>Open servers</Trans>
          </RouterButtonLink>
        );
      }
      if (failover.reasonCode === "failover_relayed_through_control" || failover.reasonCode === "mesh_off") {
        return (
          <RouterButtonLink to="/servers" size="sm" variant="secondary">
            <Trans>Open private network</Trans>
          </RouterButtonLink>
        );
      }
    }
    return null;
  };

  const parsedLagForCopy = Number.parseInt(lagInput.trim(), 10);
  const boundLossSec =
    (Number.isFinite(parsedLagForCopy) && parsedLagForCopy >= MIN_LAG_SECONDS ? parsedLagForCopy : maxLagSec) + 15;
  const defaultsSummary = t`Wait ${waitInput.trim() || String(waitSec)} s · Max lag ${lagInput.trim() || String(maxLagSec)} s`;

  return (
    <>
      <div className="database-failover-row" data-failover-state={failover.state}>
        <div className="database-failover-main">
          <div className="database-failover-head">
            <strong className="database-failover-title">
              <Trans>Automatic failover</Trans>
            </strong>
            <StatusBadge status={badge.status} label={badge.word} labelIsState />
          </div>
          <p className="database-failover-detail">{detailLine()}</p>
          {cancelError ? (
            <p role="alert" className="database-failover-banner-error">
              {cancelError}
            </p>
          ) : null}
        </div>
        <div className="database-failover-actions">{renderActions()}</div>
      </div>

      <Sheet
        open={configOpen}
        compact
        title={failover.enabled ? t`Automatic failover settings` : t`Turn on automatic failover`}
        subtitle={standbyName ? t`${db.resource?.name ?? db.id} to ${standbyName}` : undefined}
        onClose={() => setConfigOpen(false)}
        footer={
          <>
            <Button variant="ghost" onClick={() => setConfigOpen(false)}>
              <Trans>Cancel</Trans>
            </Button>
            <Button onClick={submitConfig}>
              <Trans>Review plan</Trans>
            </Button>
          </>
        }
      >
        <div className="database-failover-sheet">
          <p className="database-line">
            <Trans>
              Writes stay fast, and failover can lose up to {String(boundLossSec)} s of recent committed writes.
            </Trans>
          </p>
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
        </div>
      </Sheet>
    </>
  );
}
