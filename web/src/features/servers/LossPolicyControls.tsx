// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, ChangeState } from "@dockwell/api";
import { Button, SelectField, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useMemo, useState } from "react";
import "./LossPolicyControls.css";

import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";

type Target = { serviceId: string } | { pool: string };
type Policy = "inherit" | "enabled" | "disabled";

export function LossPolicyControls({
  target,
  enabled,
  boundSeconds,
  onApplied,
}: {
  target: Target;
  enabled?: boolean | undefined;
  boundSeconds?: number | undefined;
  onApplied: () => void;
}) {
  const { t } = useLingui();
  const may = useMay()(ChangeService.method.planFleetPlacement, { install: true });
  const sheet = useChangeSheet();
  const transport = useTransport();
  const client = useMemo(() => createClient(ChangeService, transport), [transport]);
  const [settings, setSettings] = useState<{ policy: Policy; minutes: string }>();
  if (!may.allowed) return null;

  const current: Policy = enabled === undefined && "serviceId" in target ? "inherit" : enabled ? "enabled" : "disabled";
  const minutes = String((boundSeconds || 300) / 60);
  const want = settings ?? { policy: current, minutes };
  const bound = Number(want.minutes) * 60;
  const changed = want.policy !== current || (want.policy === "enabled" && want.minutes !== minutes);
  const valid = want.policy !== "enabled" || (Number.isSafeInteger(bound) && bound >= 120 && bound <= 4294967295);
  const review = () => {
    sheet.open({
      kind: "plan",
      make: () =>
        client.planFleetPlacement({
          ...target,
          ...(want.policy === "inherit" ? {} : { enabled: want.policy === "enabled" }),
          boundSeconds: want.policy === "enabled" ? bound : 0,
        }),
      onClose: (after) => {
        if (after?.state === ChangeState.APPLIED) {
          setSettings(undefined);
          onApplied();
        }
      },
    });
  };
  return (
    <div className="loss-policy-controls">
      <SelectField
        label={t`When a server is lost`}
        size="sm"
        value={want.policy}
        onChange={(e) => {
          const policy = e.currentTarget.value;
          if (policy === "inherit" || policy === "enabled" || policy === "disabled") setSettings({ ...want, policy });
        }}
        options={[
          ...("serviceId" in target ? [{ value: "inherit", label: t`Use pool policy` }] : []),
          { value: "enabled", label: t`Replace stateless replicas` },
          { value: "disabled", label: t`Keep current placements` },
        ]}
      />
      {want.policy === "enabled" ? (
        <TextField
          type="number"
          min={2}
          size="sm"
          label={t`Wait (minutes)`}
          value={want.minutes}
          onChange={(e) => setSettings({ ...want, minutes: e.currentTarget.value })}
        />
      ) : null}
      <Button size="sm" disabled={!changed || !valid} onClick={review}>
        <Trans>Review recovery policy</Trans>
      </Button>
    </div>
  );
}

export function RebalanceButton({
  servers,
  target,
  onApplied,
}: {
  servers: readonly string[];
  target: { serviceId: string } | { serverId: string };
  onApplied: () => void;
}) {
  const may = useMay()(ChangeService.method.planFleetPlacement, { install: true });
  const transport = useTransport();
  const client = useMemo(() => createClient(ChangeService, transport), [transport]);
  const sheet = useChangeSheet();
  const [source, destination] = servers;
  if (!may.allowed || !source || !destination) return null;
  return (
    <div className="loss-policy-rebalance">
      <span className="loss-policy-sentence">
        <Trans>
          Move one replica from <code>{source}</code> to the preferred server <code>{destination}</code>
        </Trans>
      </span>
      <Button
        size="sm"
        onClick={() =>
          sheet.open({
            kind: "plan",
            make: () => client.planFleetPlacement({ ...target, rebalance: true }),
            onClose: (after) => {
              if (after?.state === ChangeState.APPLIED) onApplied();
            },
          })
        }
      >
        <Trans>Rebalance</Trans>
      </Button>
    </div>
  );
}
