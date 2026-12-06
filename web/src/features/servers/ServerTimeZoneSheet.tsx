// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type Server } from "@dockwell/api";
import { Button, Callout, Loading, SelectField, Sheet } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { type FormEvent, useId, useMemo, useState } from "react";

import { useChangeSheet } from "../changes/ChangeSheet";
import { useReadAgainOnceOver } from "../changes/follow";
import { ReadFailed } from "../shell/ReadFailed";
import { AgentOutdated, isAgentOutdated } from "./AgentOutdated";
import { ServerSheetName } from "./ServerSheetName";

export interface ServerTimeZoneSheetProps {
  server: Server;
  currentZone: string;
  timeZones: readonly string[] | undefined;
  loading?: boolean;
  error?: unknown;
  onRetry?: () => void;
  retrying?: boolean;
  onClose: () => void;
  /** Optional custom planner (used by ToolboxPage). Omit to plan directly through ChangeService. */
  onPlan?: (zone: string) => void;
  /** Called once the planned time zone change settles (used when onPlan is omitted). */
  onChanged?: () => void;
}

/**
 * Shared time zone picker sheet used by both Server Settings and Host Toolbox.
 * Plans changes through ChangeService.planHostToolbox as a reviewed revision.
 */
export function ServerTimeZoneSheet({
  server,
  currentZone,
  timeZones,
  loading = false,
  error,
  onRetry,
  retrying = false,
  onClose,
  onPlan,
  onChanged,
}: ServerTimeZoneSheetProps) {
  const { t } = useLingui();
  const form = useId();
  const transport = useTransport();
  const changeSheet = useChangeSheet();
  const readAgain = useReadAgainOnceOver(() => onChanged?.());
  const [selected, setSelected] = useState<string>();
  const value = selected ?? (currentZone || timeZones?.[0] || "UTC");
  const options = useMemo(() => {
    const list = timeZones && timeZones.length > 0 ? timeZones : value ? [value] : ["UTC"];
    const unique = list.includes(value) ? list : [value, ...list];
    return unique.map((z) => ({ value: z, label: z }));
  }, [timeZones, value]);
  const ready = !loading && !error && Boolean(timeZones?.length) && value !== "" && value !== currentZone;

  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (!ready) return;
    if (onPlan) {
      onPlan(value);
      return;
    }
    onClose();
    const client = createClient(ChangeService, transport);
    changeSheet.open({
      kind: "plan",
      planningLabel: t`Checking the server`,
      make: () =>
        client.planHostToolbox({
          serverId: server.id,
          operation: { operation: { case: "timeZone", value } },
        }),
      onClose: readAgain,
    });
  };

  return (
    <Sheet
      open
      compact
      title={t`Time zone`}
      subtitle={<ServerSheetName name={server.name} />}
      onClose={onClose}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" icon="commit" type="submit" form={form} disabled={!ready}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      {isAgentOutdated(error) ? (
        <AgentOutdated server={server}>{t`This agent needs an update to change the time zone.`}</AgentOutdated>
      ) : error ? (
        <ReadFailed
          error={error}
          title={t`Dockwell can't read ${server.name}'s time zones`}
          onRetry={onRetry}
          retrying={retrying}
        />
      ) : loading ? (
        <Loading label={t`Reading time zones`} />
      ) : !timeZones?.length ? (
        <Callout tone="warning">
          <Trans>This server didn't list any installed time zones.</Trans>
        </Callout>
      ) : (
        <form id={form} onSubmit={submit}>
          <SelectField
            label={t`Time zone`}
            hint={t`Times on this server, its logs and its schedules use it.`}
            value={value}
            onChange={(event) => setSelected(event.target.value)}
            options={options}
          />
        </form>
      )}
    </Sheet>
  );
}
