// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  type ControlMove,
  ControlMoveFollow,
  ControlMovePanel,
  type ControlMovePlan,
  ControlMoveService,
  ControlMoveState,
  type StartControlMoveResponse,
  StepUpAction,
} from "@dockwell/api";
import { Button, Callout, Panel, SegmentedControl, Sheet, StatusBadge, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useState } from "react";
import { sentence } from "../../lib/errors";
import { formatDay } from "../../lib/format";
import { useMay } from "../auth/may";
import { StepUpDeclined, withStepUpIfAsked } from "../auth/stepUp";
import { CopyCommand } from "../system/CopyCommand";

/** How often a move under way is read again: a ticket waiting, a handover, servers coming back. */
const FOLLOW_MS = 5_000;

/** Whether a move still changes on its own, so the panel follows it. */
function underWay(move: ControlMove | undefined): boolean {
  if (!move) return false;
  return (
    move.state === ControlMoveState.READY ||
    move.state === ControlMoveState.HANDING_OVER ||
    (move.here && move.state === ControlMoveState.MOVED)
  );
}

/**
 * Moving the control plane to another machine (ADR 0126): on the control server it
 * moves from, the plan, the passkey and the command for the new machine; on the one
 * it moved to, which servers are back, and confirming it, which ends the way back.
 */
export function MovePanel({ panelDomain }: { panelDomain: string }) {
  const { t, i18n } = useLingui();
  const may = useMay();
  const transport = useTransport();
  const client = createClient(ControlMoveService, transport);
  const [sheet, setSheet] = useState(false);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<string>();
  const got = useQuery(
    ControlMoveService.method.getControlMove,
    {},
    {
      refetchInterval: (q) => (sheet || underWay(q.state.data?.move) ? FOLLOW_MS : false),
    },
  );
  const move = got.data?.move;
  const canStart = may(ControlMoveService.method.startControlMove).allowed;
  const canConfirm = may(ControlMoveService.method.confirmControlMove).allowed;
  const canCancel = may(ControlMoveService.method.cancelControlMove).allowed;
  const run = async (action: () => Promise<unknown>) => {
    setBusy(true);
    setFailure(undefined);
    try {
      await action();
      await got.refetch();
    } catch (err) {
      if (!(err instanceof StepUpDeclined)) setFailure(sentence(err));
    } finally {
      setBusy(false);
    }
  };
  const confirm = (m: ControlMove) =>
    run(() =>
      withStepUpIfAsked(transport, StepUpAction.CONFIRM_CONTROL_MOVE, m.id, (proof) =>
        client.confirmControlMove({ moveId: m.id, proof }),
      ),
    );
  const cancel = (m: ControlMove) => run(() => client.cancelControlMove({ moveId: m.id }));

  let body = null;
  let actions = null;
  if (move?.here && move.state === ControlMoveState.MOVED) {
    const from = move.fromServerName || move.fromServer;
    const back = move.servers.filter((s) => s.arrived).length;
    actions = canConfirm ? (
      <Button size="sm" variant="primary" loading={busy} onClick={() => void confirm(move)}>
        <Trans>Confirm move</Trans>
      </Button>
    ) : null;
    body = (
      <>
        <Callout tone="info" title={t`The control plane moved here from ${from}`}>
          {move.wayBackUntil
            ? t`Until you confirm it, the old control server can undo it, until ${formatDay(timestampDate(move.wayBackUntil), i18n.locale)}.`
            : t`Until you confirm it, the old control server can undo it.`}
        </Callout>
        <ul className="cp-move-servers" aria-label={t`Servers since the move, ${back} of ${move.servers.length} back`}>
          {move.servers.map((s) => (
            <li key={s.id} className="cp-move-server">
              <span className="cp-move-name">{s.name}</span>
              {s.arrived ? (
                <StatusBadge
                  status="healthy"
                  label={t({ message: "Back", context: "a server reached the new control server" })}
                  labelIsState
                />
              ) : (
                <StatusBadge status="unknown" label={t`Not back yet`} labelIsState />
              )}
              {!s.arrived && s.repointCommand ? (
                <CopyCommand command={s.repointCommand} className="cp-move-command" />
              ) : null}
            </li>
          ))}
        </ul>
      </>
    );
  } else if (move?.state === ControlMoveState.READY) {
    const until = move.expires ? timestampDate(move.expires) : undefined;
    actions = canCancel ? (
      <Button size="sm" loading={busy} onClick={() => void cancel(move)}>
        <Trans>Cancel move</Trans>
      </Button>
    ) : null;
    body = (
      <p className="cp-text">
        {until
          ? t`The ticket for ${move.address} works once, until ${until.toLocaleTimeString(i18n.locale, { hour: "2-digit", minute: "2-digit" })}.`
          : t`The ticket for ${move.address} works once.`}
      </p>
    );
  } else if (move?.state === ControlMoveState.HANDING_OVER) {
    body = (
      <p className="cp-text" role="status">
        {t`Handing the control plane over to ${move.receiver || move.address}. Changes wait until it's done.`}
      </p>
    );
  } else {
    actions = canStart ? (
      <Button size="sm" icon="arrow-right" onClick={() => setSheet(true)}>
        <Trans>Move control server</Trans>
      </Button>
    ) : null;
    body = (
      <>
        <p className="cp-text">
          {move?.here && move.state === ControlMoveState.CONFIRMED && move.movedAt
            ? t`Moved here from ${move.fromServerName || move.fromServer} on ${formatDay(timestampDate(move.movedAt), i18n.locale)}.`
            : t`Move the panel and API to another machine. This server stays as one of its servers, with everything on it.`}
        </p>
        {move && !move.here && move.state === ControlMoveState.CANCELLED && move.problem ? (
          <p className="cp-note">{t`The last move, to ${move.address}, didn't happen: ${move.problem}.`}</p>
        ) : null}
      </>
    );
  }
  return (
    <Panel
      title={t({ message: "Move", context: "moving the control plane to another machine" })}
      className="cp-wide"
      actions={actions}
    >
      <div className="cp-body" aria-busy={got.isPending}>
        {body}
        {failure ? (
          <Callout tone="critical" title={t`The move didn't go ahead`}>
            {failure}
          </Callout>
        ) : null}
      </div>
      {sheet ? (
        <MoveSheet
          panelDomain={panelDomain}
          close={() => {
            setSheet(false);
            void got.refetch();
          }}
        />
      ) : null}
    </Panel>
  );
}

/** Where the control plane moves, what that does, and the command for the new machine. */
function MoveSheet({ panelDomain, close }: { panelDomain: string; close: () => void }) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const client = createClient(ControlMoveService, transport);
  const [address, setAddress] = useState("");
  const [panel, setPanel] = useState<ControlMovePanel>(ControlMovePanel.UNSPECIFIED);
  const [plan, setPlan] = useState<ControlMovePlan>();
  const [problem, setProblem] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [started, setStarted] = useState<StartControlMoveResponse>();
  // The plan follows what's typed, a moment after typing stops.
  useEffect(() => {
    const typed = address.trim();
    if (!typed) {
      setPlan(undefined);
      setProblem(undefined);
      return;
    }
    let live = true;
    const timer = setTimeout(() => {
      createClient(ControlMoveService, transport)
        .planControlMove({ address: typed, panel })
        .then((res) => {
          if (!live) return;
          setPlan(res.plan);
          setProblem(undefined);
          if (panel === ControlMovePanel.UNSPECIFIED && res.plan?.panel) setPanel(res.plan.panel);
        })
        .catch((err: unknown) => {
          if (!live) return;
          setPlan(undefined);
          setProblem(sentence(err));
        });
    }, 400);
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [address, panel, transport]);
  const start = async () => {
    if (!plan) return;
    setBusy(true);
    setProblem(undefined);
    try {
      const res = await withStepUpIfAsked(transport, StepUpAction.START_CONTROL_MOVE, plan.digest, (proof) =>
        client.startControlMove({ address: address.trim(), panel: plan.panel, digest: plan.digest, proof }),
      );
      setStarted(res);
    } catch (err) {
      if (!(err instanceof StepUpDeclined)) setProblem(sentence(err));
    } finally {
      setBusy(false);
    }
  };
  const blocked = !plan || plan.blockers.length > 0;
  const until = started?.move?.expires ? timestampDate(started.move.expires) : undefined;
  return (
    <Sheet
      open
      onClose={close}
      title={started ? t`Run this on the new machine` : t`Move control server`}
      footer={
        started ? (
          <Button variant="primary" onClick={close}>
            <Trans>Done</Trans>
          </Button>
        ) : (
          <>
            <Button onClick={close}>
              <Trans>Close</Trans>
            </Button>
            <Button variant="primary" loading={busy} disabled={blocked} onClick={() => void start()}>
              <Trans>Start move</Trans>
            </Button>
          </>
        )
      }
    >
      {started ? (
        <div className="cp-body cp-move-started">
          <p className="cp-text">
            {until
              ? t`As root, within 30 minutes. The ticket works once, until ${until.toLocaleTimeString(i18n.locale, { hour: "2-digit", minute: "2-digit" })}.`
              : t`As root, within 30 minutes. The ticket works once.`}
          </p>
          <span className="settings-meta">{t`On a new machine`}</span>
          <CopyCommand command={started.installCommand} className="cp-move-command" />
          <span className="settings-meta">{t`Where Dockwell is installed`}</span>
          <CopyCommand command={started.receiveCommand} className="cp-move-command" />
          <span className="settings-meta">{t`Ticket, which the command asks for`}</span>
          <CopyCommand command={started.ticket} className="cp-move-command" />
          <Callout tone="info" title={t`This panel goes away during the handover`}>
            {t`Once the new machine has the control plane, open the panel there.`}
          </Callout>
        </div>
      ) : (
        <div className="cp-body">
          <TextField
            label={t`New machine's address`}
            hint={t`As your servers will reach it: a domain, or an IP address`}
            placeholder="cp.example.com"
            autoComplete="off"
            spellCheck={false}
            value={address}
            error={problem}
            onChange={(e) => setAddress(e.target.value)}
          />
          {panelDomain ? (
            <SegmentedControl<string>
              label={t`Panel at ${panelDomain}`}
              value={String(panel === ControlMovePanel.UNSPECIFIED ? ControlMovePanel.DNS : panel)}
              onChange={(v) => setPanel(Number(v) as ControlMovePanel)}
              options={[
                { value: String(ControlMovePanel.DNS), label: t`The new machine serves it` },
                { value: String(ControlMovePanel.PROXY), label: t`A tunnel serves it` },
              ]}
            />
          ) : null}
          {plan ? <PlanView plan={plan} /> : null}
        </div>
      )}
    </Sheet>
  );
}

/** What a move does: its steps, how each server follows, and what to know first. */
function PlanView({ plan }: { plan: ControlMovePlan }) {
  const { t } = useLingui();
  const follow = (f: ControlMoveFollow) => {
    switch (f) {
      case ControlMoveFollow.DNS:
        return t`Follows by DNS`;
      case ControlMoveFollow.TOLD:
        return t`Told the new address`;
      case ControlMoveFollow.OLD_CONTROL_SERVER:
        return t`Stays as a server, with everything on it`;
      default:
        return t`Needs a command once it's done`;
    }
  };
  return (
    <section className="cp-move-plan" aria-label={t`What the move does`}>
      {plan.blockers.map((b) => (
        <Callout key={b} tone="critical" title={t`Can't start yet`}>
          {b}.
        </Callout>
      ))}
      <ol className="cp-move-steps">
        {plan.steps.map((s) => (
          <li key={s}>{s}.</li>
        ))}
      </ol>
      {plan.servers.length > 0 ? (
        <ul className="cp-move-servers" aria-label={t`Servers`}>
          {plan.servers.map((s) => (
            <li key={s.id} className="cp-move-server">
              <span className="cp-move-name">{s.name}</span>
              <span className="settings-meta">{follow(s.follow)}</span>
            </li>
          ))}
        </ul>
      ) : null}
      {plan.warnings.map((w) => (
        <p key={w} className="cp-note">
          {w}.
        </p>
      ))}
    </section>
  );
}
