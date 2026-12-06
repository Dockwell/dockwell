// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery } from "@connectrpc/connect-query";
import { LogService } from "@dockwell/api";
import { Button, Callout, Loading, Panel, Sheet, SkeletonRows } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { sentence } from "../../lib/errors";
import { useMay } from "../auth/may";

export function CaddyLogButton({ serverId }: { serverId: string }) {
  const { t } = useLingui();
  const mayRead = useMay()(LogService.method.readLogs, { install: true });
  const [open, setOpen] = useState(false);
  return (
    <>
      <Button size="sm" variant="ghost" onClick={() => setOpen(true)} {...mayRead.off}>
        <Trans>Show Caddy's log</Trans>
      </Button>
      {open ? (
        <Sheet open title={t`Caddy's log`} onClose={() => setOpen(false)}>
          <IngressLog serverId={serverId} bare />
        </Sheet>
      ) : null}
    </>
  );
}

export function IngressLog({ serverId, bare }: { serverId: string; bare?: boolean }) {
  const { t } = useLingui();
  const read = useQuery(
    LogService.method.readLogs,
    { server: serverId, id: "dockwell-ingress", pageSize: 100 },
    { retry: false, refetchOnWindowFocus: false },
  );
  const lines = read.data?.chunks.flatMap((chunk) => chunk.lines.map((line) => line.text)).join("\n");
  const failure = read.error ? sentence(read.error) : read.data?.servers.find((server) => server.message)?.message;
  const body = read.isPending ? (
    <Loading label={t`Reading Caddy's log`}>
      <SkeletonRows rows={3} />
    </Loading>
  ) : failure ? (
    <ReadFailure message={failure} retry={() => void read.refetch()} loading={read.isFetching} />
  ) : lines ? (
    // biome-ignore lint/a11y/noNoninteractiveTabindex: the capped log must be keyboard-scrollable.
    <pre tabIndex={0} className="plan-ingress-log">
      {lines}
    </pre>
  ) : (
    <Trans>Caddy hasn't written any log lines.</Trans>
  );
  return bare ? (
    body
  ) : (
    <Panel title={<Trans>Caddy's log</Trans>} className="plan-ingress-diagnostic">
      {body}
    </Panel>
  );
}

export function ReadFailure({ message, retry, loading }: { message: string; retry: () => void; loading: boolean }) {
  return (
    <Callout
      tone="warning"
      actions={
        <Button size="sm" loading={loading} onClick={retry}>
          <Trans>Retry</Trans>
        </Button>
      }
    >
      {message}
    </Callout>
  );
}
