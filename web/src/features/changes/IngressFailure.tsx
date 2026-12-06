// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery } from "@connectrpc/connect-query";
import { type Change, LogService, ProcessService, type StepProgress } from "@dockwell/api";
import { Button, Callout, Loading, Panel, SkeletonRows } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { sentence } from "../../lib/errors";
import { useMay } from "../auth/may";
import { formatEndpoint } from "../servers/ProcessDetailSheet";
import { IngressLog, ReadFailure } from "./CaddyLog";
import { MachineWords } from "./FailureNotice";

const ingressReasons = [
  "ingress_admin_timeout",
  "ingress_start",
  "ingress_admin_refused",
  "ingress_stopped",
  "ingress_ports",
  "ingress_busy",
  "ingress_config",
] as const;
type IngressStep = StepProgress & { reason: (typeof ingressReasons)[number] };
const reasons: ReadonlySet<string> = new Set(ingressReasons);

export function isIngressFailure(step: StepProgress | undefined): step is IngressStep {
  return Boolean(step?.serverId && reasons.has(step.reason));
}

export function IngressFailure({
  change,
  step,
  onRetry,
}: {
  change: Change;
  step: IngressStep;
  onRetry?: (() => void) | undefined;
}) {
  const { t } = useLingui();
  const may = useMay();
  const mayRead = may(LogService.method.readLogs, { install: true });
  const mayCheck = may(ProcessService.method.listSockets);
  const [show, setShow] = useState<"logs" | "ports">();
  const server = change.plan?.servers.find((s) => s.serverId === step.serverId)?.serverName || step.serverId;
  const messages = {
    ingress_admin_timeout: [
      t`Caddy didn't start on ${server}`,
      t`Its admin API didn't answer within 30 s, so nothing changed.`,
    ],
    ingress_start: [t`Caddy didn't start on ${server}`, t`So the route change wasn't made.`],
    ingress_admin_refused: [t`Caddy's admin API refused the agent on ${server}`, t`So the route change wasn't made.`],
    ingress_stopped: [
      t`Caddy isn't running on ${server}`,
      t`Its routes don't answer. The agent starts it again within a minute.`,
    ],
    ingress_ports: [
      t`Caddy couldn't use its ports on ${server}`,
      step.message || t`Another process is using a port Caddy needs.`,
    ],
    ingress_busy: [
      t`The ingress is busy on ${server}`,
      t`Another change held it, so this one stopped waiting and nothing changed.`,
    ],
    ingress_config: [
      t`Caddy couldn't load Dockwell's configuration on ${server}`,
      t`Caddy is running without Dockwell's routes, so this change wasn't made. The agent loads them again within a minute.`,
    ],
  };
  const [title, detail] = messages[step.reason];
  return (
    <>
      <Callout
        tone="critical"
        title={
          <MachineWords names={[server]} titleNames>
            {title}
          </MachineWords>
        }
        className="plan-failure plan-ingress-failure"
        stacked
        actions={
          step.reason === "ingress_busy" ? (
            onRetry && (
              <Button size="sm" onClick={onRetry}>
                <Trans>Try again</Trans>
              </Button>
            )
          ) : (
            <>
              <Button
                size="sm"
                aria-expanded={show === "logs"}
                onClick={() => setShow(show === "logs" ? undefined : "logs")}
                {...mayRead.off}
              >
                <Trans>Show Caddy's log</Trans>
              </Button>
              <Button
                size="sm"
                aria-expanded={show === "ports"}
                onClick={() => setShow(show === "ports" ? undefined : "ports")}
                {...mayCheck.off}
              >
                <Trans>Check ports 80 and 443</Trans>
              </Button>
            </>
          )
        }
      >
        {detail}
        {step.detail && step.detail !== step.message ? (
          <details className="plan-details">
            <summary>
              <Trans>Details</Trans>
            </summary>
            <pre className="plan-details-text">{step.detail}</pre>
          </details>
        ) : null}
      </Callout>
      {show === "logs" ? <IngressLog serverId={step.serverId} /> : null}
      {show === "ports" ? <IngressPorts serverId={step.serverId} /> : null}
    </>
  );
}

function IngressPorts({ serverId }: { serverId: string }) {
  const { t } = useLingui();
  const read = useQuery(ProcessService.method.listSockets, { serverId }, { retry: false, refetchOnWindowFocus: false });
  const listening = read.data?.connections.filter(
    (socket) => socket.state === "LISTEN" || (socket.protocol.startsWith("udp") && socket.remotePort === 0),
  );
  const ports = [80, 443] as const;
  return (
    <Panel title={<Trans>Ports 80 and 443</Trans>} className="plan-ingress-diagnostic">
      {read.isPending ? (
        <Loading label={t`Checking ports 80 and 443`}>
          <SkeletonRows rows={2} />
        </Loading>
      ) : read.error ? (
        <ReadFailure message={sentence(read.error)} retry={() => void read.refetch()} loading={read.isFetching} />
      ) : (
        <dl className="plan-ingress-ports">
          {ports.map((port) => {
            const sockets = listening?.filter((socket) => socket.localPort === port) ?? [];
            return (
              <div key={port} className="plan-ingress-port">
                <dt>
                  <code>{port}</code>
                </dt>
                <dd>
                  {sockets.length ? (
                    <ul>
                      {sockets.map((socket, index) => {
                        const address = formatEndpoint(socket.localAddress, socket.localPort);
                        const protocol = socket.protocol;
                        const process = socket.processName || (socket.pid ? t`PID ${socket.pid}` : t`Unknown process`);
                        const owner = socket.container?.name || socket.unit;
                        return (
                          // The socket table can include multiple sockets on one address owned by one process.
                          // biome-ignore lint/suspicious/noArrayIndexKey: this read-only snapshot has no stable socket IDs.
                          <li key={index}>
                            <code>{owner ? `${owner} · ${process}` : process}</code>
                            {" · "}
                            <code>
                              {address} {protocol}
                            </code>
                          </li>
                        );
                      })}
                    </ul>
                  ) : read.data?.truncated ? (
                    <Trans>No listener in the sockets the agent could read.</Trans>
                  ) : (
                    <Trans>No listener</Trans>
                  )}
                </dd>
              </div>
            );
          })}
        </dl>
      )}
    </Panel>
  );
}
