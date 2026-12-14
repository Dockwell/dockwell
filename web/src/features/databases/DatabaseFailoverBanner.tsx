// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate, timestampMs } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { type Database, type DatabaseFailoverStatus, DatabaseService } from "@dockwell/api";
import { Button, Callout } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useState } from "react";

import { sentence } from "../../lib/errors";
import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { When } from "../shell/When";
import { DatabaseRebuildSheet } from "./DatabaseRebuildSheet";
import { failoverLossWords, failoverRetryWords } from "./failoverLag";

/** Computes live whole seconds remaining for an active automatic failover countdown. */
export function useFailoverCountdownSeconds(failover: DatabaseFailoverStatus | undefined): number {
  const active = failover?.state === "counting_down";
  const deadlineMs = failover?.countdownDeadline ? timestampMs(failover.countdownDeadline) : undefined;
  const fallbackMs = failover ? Number(failover.countdownRemainingMs) : 0;

  const [seconds, setSeconds] = useState<number>(() => {
    if (!active) return 0;
    if (deadlineMs !== undefined) return Math.max(0, Math.ceil((deadlineMs - Date.now()) / 1000));
    return Math.max(0, Math.ceil(fallbackMs / 1000));
  });

  useEffect(() => {
    if (!active) {
      setSeconds(0);
      return;
    }
    const next = () =>
      deadlineMs !== undefined
        ? Math.max(0, Math.ceil((deadlineMs - Date.now()) / 1000))
        : Math.max(0, Math.ceil(fallbackMs / 1000));
    setSeconds(next());
    const id = setInterval(() => {
      setSeconds((prev) =>
        deadlineMs !== undefined ? Math.max(0, Math.ceil((deadlineMs - Date.now()) / 1000)) : Math.max(0, prev - 1),
      );
    }, 1000);
    return () => clearInterval(id);
  }, [active, deadlineMs, fallbackMs]);

  return seconds;
}

export function DatabaseFailoverBanner({
  db,
  failover,
  refresh,
  onPromoteStandby,
}: {
  db: Database;
  failover: DatabaseFailoverStatus | undefined;
  refresh: () => void;
  onPromoteStandby?: () => void;
}) {
  const { t, i18n } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const may = useMay();
  const where = { environment: db.resource?.scope ?? "" };
  const canCancel = may(DatabaseService.method.cancelDatabaseFailover, where);
  const canConfigure = may(DatabaseService.method.configureDatabaseFailover, where);
  const canRebuild = may(DatabaseService.method.rebuildDatabaseReplica, where);
  const client = createClient(DatabaseService, transport);

  const seconds = useFailoverCountdownSeconds(failover);
  const [cancelling, setCancelling] = useState(false);
  const [cancelError, setCancelError] = useState("");
  const [rebuildOpen, setRebuildOpen] = useState(false);

  if (!failover) return null;

  const primaryName = failover.primaryServerName || failover.primaryServerId;
  const standbyName = failover.standbyServerName || failover.standbyServerId;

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

  const openResumeWritesPlan = () => {
    sheet.open({
      kind: "plan",
      make: () => client.configureDatabaseFailover({ id: db.id, enabled: false }),
      onDone: refresh,
    });
  };

  const retryReason =
    failover.state === "paused" ? failoverRetryWords(i18n, failover.reasonCode, primaryName, standbyName) : "";
  const retrying = Boolean(retryReason);
  if (failover.state === "counting_down" || retrying) {
    return (
      <Callout
        tone="warning"
        title={
          retrying
            ? t`Failover to ${standbyName} is waiting to retry`
            : t`${primaryName} is unreachable · Failing over to ${standbyName} in ${String(seconds)} s`
        }
        actions={
          <div className="database-replica-actions">
            {retrying && failover.blockingChangeId ? (
              <RouterButtonLink
                to="/changes/$changeId"
                params={{ changeId: failover.blockingChangeId }}
                size="sm"
                variant="secondary"
              >
                <Trans>Open change</Trans>
              </RouterButtonLink>
            ) : retrying && failover.blockingServerId ? (
              <RouterButtonLink
                to="/servers/$serverId"
                params={{ serverId: failover.blockingServerId }}
                className="database-named-action"
                title={failover.blockingServerName}
                size="sm"
                variant="secondary"
              >
                {t`Open ${failover.blockingServerName || failover.blockingServerId}`}
              </RouterButtonLink>
            ) : retrying ? (
              <RouterButtonLink to="/activity" search={{ kind: "changes" }} size="sm" variant="secondary">
                <Trans>Open Activity</Trans>
              </RouterButtonLink>
            ) : null}
            {failover.canCancel && canCancel.allowed ? (
              <Button size="sm" variant="secondary" loading={cancelling} onClick={() => void cancelFailover()}>
                <Trans>Cancel failover</Trans>
              </Button>
            ) : null}
          </div>
        }
      >
        <p className="database-failover-banner-line">
          {retrying ? (
            retryReason
          ) : (
            <Trans>
              Both the control server and {standbyName} lost contact with {primaryName}, so promotion runs once the
              write lease expires.
            </Trans>
          )}
        </p>
        {cancelError ? (
          <p role="alert" className="database-failover-banner-error">
            {cancelError}
          </p>
        ) : null}
      </Callout>
    );
  }

  if (failover.state === "promoting") {
    return (
      <Callout
        tone="info"
        title={t`Failing over to ${standbyName}`}
        actions={
          failover.activeChangeId ? (
            <RouterButtonLink
              to="/changes/$changeId"
              params={{ changeId: failover.activeChangeId }}
              size="sm"
              variant="secondary"
            >
              <Trans>Open change</Trans>
            </RouterButtonLink>
          ) : undefined
        }
      >
        <p className="database-failover-banner-line">
          {failover.reasonCode === "failover_relay_draining" ? (
            <Trans>The database is down while {standbyName} applies its received relay logs.</Trans>
          ) : (
            <Trans>Promoting {standbyName} to primary and updating linked apps on the private network.</Trans>
          )}
        </p>
      </Callout>
    );
  }

  if (failover.state === "failed_over") {
    const outcome = failover.lastOutcome;
    const toName = outcome?.toServerName || primaryName;
    const rebuildId = failover.rebuildServerId || outcome?.fromServerId || "";
    const rebuildName = failover.rebuildServerName || outcome?.fromServerName || rebuildId;
    const loss = outcome && !outcome.synchronous ? failoverLossWords(i18n, outcome.lossBoundSeconds) : "";
    const changeId = failover.blockingChangeId || failover.activeChangeId || outcome?.changeId || "";
    const incomplete = failover.reasonCode === "failover_change_incomplete";
    const canReview = may(DatabaseService.method.planRemainingFailoverSteps, where);

    return (
      <>
        <Callout
          tone={incomplete ? "critical" : "warning"}
          title={
            incomplete ? (
              t`Failover to ${toName} left deployments unfinished`
            ) : outcome?.at ? (
              <When at={timestampDate(outcome.at)}>{(when) => t`Failed over to ${toName} ${when}`}</When>
            ) : (
              t`Failed over to ${toName}`
            )
          }
          actions={
            <div className="database-replica-actions">
              {incomplete && changeId && canReview.allowed ? (
                <Button
                  size="sm"
                  variant="primary"
                  onClick={() =>
                    sheet.open({
                      kind: "plan",
                      make: async () => {
                        const result = await client.planRemainingFailoverSteps({ id: db.id, changeId });
                        if (result.change) return result;
                        refresh();
                        return { nothing: t`No deployments remain after failover.` };
                      },
                      onDone: refresh,
                    })
                  }
                >
                  <Trans>Review remaining steps</Trans>
                </Button>
              ) : null}
              {failover.canRebuild && rebuildId && canRebuild.allowed ? (
                <Button
                  size="sm"
                  variant={incomplete ? "secondary" : "primary"}
                  className="database-named-action"
                  title={rebuildName}
                  onClick={() => setRebuildOpen(true)}
                >
                  {t`Rebuild ${rebuildName} as replica`}
                </Button>
              ) : rebuildId ? (
                <RouterButtonLink
                  to="/servers/$serverId"
                  className="database-named-action"
                  title={rebuildName}
                  params={{ serverId: rebuildId }}
                  size="sm"
                  variant="secondary"
                >
                  {t`Open ${rebuildName}`}
                </RouterButtonLink>
              ) : null}
              {changeId ? (
                <RouterButtonLink
                  to="/changes/$changeId"
                  params={{ changeId }}
                  size="sm"
                  variant={incomplete ? "secondary" : "ghost"}
                >
                  <Trans>Open change</Trans>
                </RouterButtonLink>
              ) : null}
            </div>
          }
        >
          <p className="database-failover-banner-line">
            {incomplete ? (
              <Trans>Linked apps may still use the old primary.</Trans>
            ) : outcome?.synchronous ? (
              <Trans>
                Zero committed writes were lost, and automatic failover is turned off until you rebuild a standby.
              </Trans>
            ) : loss ? (
              loss
            ) : (
              <Trans>Automatic failover is turned off until you rebuild a standby.</Trans>
            )}
          </p>
        </Callout>
        {rebuildId ? (
          <DatabaseRebuildSheet
            open={rebuildOpen}
            onClose={() => setRebuildOpen(false)}
            db={db}
            serverId={rebuildId}
            serverName={rebuildName}
            failover={failover}
            refresh={refresh}
          />
        ) : null}
      </>
    );
  }

  if (failover.state === "degraded" && failover.reasonCode === "failover_sync_stalled") {
    const targetId = failover.blockingServerId || failover.standbyServerId;
    const targetName = failover.blockingServerName || standbyName || targetId;
    return (
      <Callout
        tone="critical"
        title={
          targetName
            ? t`Writes on ${primaryName} are waiting on ${targetName}`
            : t`Writes on ${primaryName} are waiting on the standby`
        }
        actions={
          <div className="database-replica-actions">
            {canConfigure.allowed ? (
              <Button size="sm" variant="primary" onClick={openResumeWritesPlan}>
                <Trans>Resume writes without standby</Trans>
              </Button>
            ) : null}
            {targetId ? (
              <RouterButtonLink
                to="/servers/$serverId"
                className="database-named-action"
                title={targetName}
                params={{ serverId: targetId }}
                size="sm"
                variant={canConfigure.allowed ? "secondary" : "primary"}
              >
                {t`Open ${targetName}`}
              </RouterButtonLink>
            ) : null}
          </div>
        }
      >
        <p className="database-failover-banner-line">
          {targetName ? (
            <Trans>{targetName} disconnected while synchronous failover is on.</Trans>
          ) : (
            <Trans>The standby disconnected while synchronous failover is on.</Trans>
          )}
        </p>
      </Callout>
    );
  }

  if (failover.state === "degraded" && failover.reasonCode === "failover_primary_stop_pending") {
    const serverId = failover.blockingServerId || failover.primaryServerId;
    const name = failover.blockingServerName || primaryName;
    return (
      <Callout
        tone="critical"
        title={t`${name} cannot confirm its database stopped`}
        actions={
          serverId ? (
            <RouterButtonLink
              to="/servers/$serverId"
              className="database-named-action"
              title={name}
              params={{ serverId }}
              size="sm"
              variant="primary"
            >
              {t`Open ${name}`}
            </RouterButtonLink>
          ) : undefined
        }
      >
        <p className="database-failover-banner-line">
          <Trans>Writes are unavailable and automatic failover is waiting. Check Docker on {name}.</Trans>
        </p>
      </Callout>
    );
  }

  if (failover.state === "degraded" && failover.reasonCode === "failover_failed") {
    const targetId = failover.blockingServerId || failover.lastOutcome?.toServerId || failover.standbyServerId;
    const targetName = failover.blockingServerName || failover.lastOutcome?.toServerName || standbyName || targetId;
    const changeId = failover.blockingChangeId || failover.activeChangeId || failover.lastOutcome?.changeId || "";
    const fromName = failover.lastOutcome?.fromServerName || primaryName;
    return (
      <Callout
        tone="critical"
        title={
          targetName ? t`Automatic failover to ${targetName} did not confirm` : t`Automatic failover did not confirm`
        }
        actions={
          <div className="database-replica-actions">
            {changeId ? (
              <RouterButtonLink to="/changes/$changeId" params={{ changeId }} size="sm" variant="primary">
                <Trans>Open change</Trans>
              </RouterButtonLink>
            ) : null}
            {targetId ? (
              <RouterButtonLink
                to="/servers/$serverId"
                className="database-named-action"
                title={targetName}
                params={{ serverId: targetId }}
                size="sm"
                variant={changeId ? "secondary" : "primary"}
              >
                {t`Open ${targetName}`}
              </RouterButtonLink>
            ) : null}
          </div>
        }
      >
        <p className="database-failover-banner-line">
          {failover.failureReason === "relay_applier_failed" ? (
            <Trans>
              The standby could not apply its relay logs. Writes are unavailable. Open the change to see the SQL error,
              fix it, and resume promotion.
            </Trans>
          ) : failover.failureReason === "relay_applier_stalled" ? (
            <Trans>
              The standby stopped making progress on its relay logs. Writes are unavailable. Check replication and
              resume promotion.
            </Trans>
          ) : fromName && targetName ? (
            <Trans>
              {fromName} stopped taking writes. {targetName} did not confirm promotion yet. Open the change or check{" "}
              {targetName}.
            </Trans>
          ) : (
            <Trans>
              The old primary stopped taking writes. The standby did not confirm promotion yet. Open the change or check
              the standby.
            </Trans>
          )}
        </p>
      </Callout>
    );
  }

  if (failover.state === "paused" && failover.reasonCode === "failover_primary_locally_fenced") {
    const blockingId = failover.blockingServerId || failover.primaryServerId;
    const blockingName = failover.blockingServerName || primaryName || blockingId;
    return (
      <Callout
        tone="warning"
        title={blockingName ? t`${blockingName} is stopped and fenced` : t`The primary is stopped and fenced`}
        actions={
          onPromoteStandby || blockingId ? (
            <div className="database-replica-actions">
              {onPromoteStandby ? (
                <Button size="sm" variant="primary" onClick={onPromoteStandby}>
                  <Trans>Promote replica</Trans>
                </Button>
              ) : null}
              {blockingId ? (
                <RouterButtonLink
                  to="/servers/$serverId"
                  className="database-named-action"
                  title={blockingName}
                  params={{ serverId: blockingId }}
                  size="sm"
                  variant={onPromoteStandby ? "secondary" : "primary"}
                >
                  {t`Open ${blockingName}`}
                </RouterButtonLink>
              ) : null}
            </div>
          ) : undefined
        }
      >
        <p className="database-failover-banner-line">
          <Trans>The replica may hold the only usable copy.</Trans>
        </p>
      </Callout>
    );
  }

  if (failover.state === "paused" && failover.reasonCode === "failover_restore_mismatch") {
    const blockingId = failover.blockingServerId || failover.standbyServerId;
    const blockingName = failover.blockingServerName || failover.standbyServerName || blockingId;
    return (
      <Callout
        tone="warning"
        title={t`Automatic failover suspended after restore`}
        actions={
          onPromoteStandby || blockingId ? (
            <div className="database-replica-actions">
              {onPromoteStandby ? (
                <Button size="sm" variant="primary" onClick={onPromoteStandby}>
                  <Trans>Promote replica</Trans>
                </Button>
              ) : null}
              {blockingId ? (
                <RouterButtonLink
                  to="/servers/$serverId"
                  className="database-named-action"
                  title={blockingName}
                  params={{ serverId: blockingId }}
                  size="sm"
                  variant={onPromoteStandby ? "secondary" : "primary"}
                >
                  {t`Open ${blockingName}`}
                </RouterButtonLink>
              ) : null}
            </div>
          ) : undefined
        }
      >
        <p className="database-failover-banner-line">
          {blockingName ? (
            <Trans>
              {blockingName} already moved ahead of this backup, so write leases and automatic failover are suspended.
            </Trans>
          ) : (
            <Trans>
              A database server already moved ahead of this backup, so write leases and automatic failover are
              suspended.
            </Trans>
          )}
        </p>
      </Callout>
    );
  }

  if (failover.state === "paused" && failover.reasonCode === "failover_reboot_failed") {
    return (
      <Callout
        tone="warning"
        title={t`Automatic failover paused after failed reboot on ${primaryName}`}
        actions={
          <div className="database-replica-actions">
            {failover.blockingChangeId ? (
              <RouterButtonLink
                to="/changes/$changeId"
                params={{ changeId: failover.blockingChangeId }}
                size="sm"
                variant="secondary"
              >
                <Trans>Open change</Trans>
              </RouterButtonLink>
            ) : null}
            {failover.primaryServerId ? (
              <RouterButtonLink
                to="/servers/$serverId"
                className="database-named-action"
                title={primaryName}
                params={{ serverId: failover.primaryServerId }}
                size="sm"
                variant="ghost"
              >
                {t`Open ${primaryName}`}
              </RouterButtonLink>
            ) : null}
          </div>
        }
      >
        <p className="database-failover-banner-line">
          <Trans>
            {primaryName} did not finish its planned reboot, so automatic failover stays paused during recovery.
          </Trans>
        </p>
      </Callout>
    );
  }

  return null;
}
