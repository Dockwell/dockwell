// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { durationFromMs, timestampDate } from "@bufbuild/protobuf/wkt";
import { type Client, ConnectError, createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  ChangeState,
  type FleetRollout,
  FleetRolloutSchema,
  type Server,
  ServerService,
  SystemServiceAction,
} from "@dockwell/api";
import {
  Button,
  cx,
  FleetGrid,
  type FleetServer,
  Icon,
  type IconName,
  PHONE_QUERY,
  SegmentedControl,
  SelectField,
  StatusBadge,
  Switch,
  TextField,
  useMediaQuery,
  useUIStrings,
} from "@dockwell/ui";
import { i18n } from "@lingui/core";
import { msg, plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useQuery as useAnyQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { type ReactNode, useId, useMemo, useState } from "react";

import { formatDay } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { planRefusal } from "../changes/plan";
import { Connecting } from "../servers/FleetNotes";
import { LabelChips } from "../servers/LabelChips";
import {
  fleetLabels,
  groupBy,
  isProblem,
  labelSuggestions,
  matchesSelector,
  parseSelector,
  parseTerm,
  quickLabels,
  type Selector,
  selectorText,
  termText,
} from "../servers/labels";
import { serverStateKind, useServerState } from "../servers/serverState";
import { useServerTiles } from "../servers/tiles";
import { useFleet } from "../servers/useFleet";
import { Page } from "../shell/Page";
import type { ActionKind, FleetActionSearch } from "./actionKind";
import { useDockerVersions } from "./dockerVersions";
import { agentRelease, connected, inOrder, runs, waveSizes } from "./rollout";
import { useRotation } from "./SshRotation";
import "./FleetActionPage.css";

/** What a unit action does, of those a fleet runs. */
type UnitVerb = "restart" | "reload" | "start" | "stop";

const UNIT_ACTIONS: Record<UnitVerb, SystemServiceAction> = {
  restart: SystemServiceAction.RESTART,
  reload: SystemServiceAction.RELOAD,
  start: SystemServiceAction.START,
  stop: SystemServiceAction.STOP,
};

/** How many servers a target names one by one, before it draws them as tiles. */
const NAMED_UP_TO = 12;

/** What a system service's name may be, as the control plane takes it. */
const SERVICE_NAME = /^(?:[A-Za-z0-9:_.@\\-]+\.(?:service|socket)|[A-Za-z0-9_][A-Za-z0-9_.@-]*)$/;

/**
 * New fleet action, as Fleet-Action lays it out (ADR 0094): the servers, by a
 * selector or as picked on Servers, with their tiles; the action; the rollout, its
 * waves drawn as they'd run; and a summary beside them, with Review plan, which
 * opens the plan sheet with its waves. Nothing runs until the plan is applied.
 */
export function FleetActionPage({
  search,
  onSearch,
}: {
  search: FleetActionSearch;
  onSearch: (next: FleetActionSearch, how?: { replace?: boolean }) => void;
}) {
  const { t } = useLingui();
  const fleet = useFleet();
  const all = useMemo(() => (fleet.status === "connecting" ? [] : inOrder(fleet.servers)), [fleet]);
  const picked = useMemo(() => search.servers?.split(",").filter(Boolean), [search.servers]);
  const selector = useMemo(() => parseSelector(search.selector ?? ""), [search.selector]);
  const targets = useMemo(
    () => (picked ? all.filter((s) => picked.includes(s.id)) : all.filter((s) => matchesSelector(selector, s.labels))),
    [all, picked, selector],
  );
  const [action, setAction] = useState<ActionKind>(search.action ?? "updates");
  const [everyUpdate, setEveryUpdate] = useState(false);
  // A reboot may move each server's replicas to servers it doesn't reboot first (ADR 0118).
  const [drainFirst, setDrainFirst] = useState(false);
  const [moveDocker, setMoveDocker] = useState(search.drain ?? false);
  const [perPool, setPerPool] = useState(search.perPool ?? "1");
  const [unitName, setUnitName] = useState("");
  const [unitVerb, setUnitVerb] = useState<UnitVerb>("restart");
  const rotation = useRotation(
    action === "ssh" ? targets.filter(connected) : [],
    search,
    !search.selector && targets.length === 1,
  );
  const required = action === "ssh" && rotation.forceCanary;
  const [first, setCanary] = useState(!search.noCanary);
  const canary = required || first;
  const [batch, setBatch] = useState(search.batch ?? "");
  const [pause, setPause] = useState(search.pause ?? "");
  const [stopOnFailure, setStopFirst] = useState(!search.keepGoing);
  const stopFirst = action === "docker" || stopOnFailure;
  const release = agentRelease(all);
  const [version, setVersion] = useState(search.version ?? "");
  const docker = useDockerVersions(action === "docker" ? targets.filter(connected) : [], version);
  const transport = useTransport();
  const eligible = targets.filter(connected).map((s) => s.id);
  const mayCheck = useMay()(ChangeService.method.planDockerUpgrade, { install: true }).allowed;
  const placement = useAnyQuery({
    queryKey: ["dockerDrain", eligible],
    enabled:
      action === "docker" &&
      mayCheck &&
      eligible.length > 0 &&
      docker.read.isSuccess &&
      docker.read.data.some((s) => s.install && !s.install.refusal),
    retry: false,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) =>
      (
        await createClient(ChangeService, transport).planDockerUpgrade(
          {
            serverIds: eligible,
            checkDrain: true,
          },
          { signal },
        )
      ).canDrain,
  });
  const phone = useMediaQuery(PHONE_QUERY);
  const shared = useSharedServices(action === "unit" ? targets : []);
  const services = shared.names;
  const servicesId = useId();

  if (fleet.status === "connecting") {
    return (
      <Page width="wide" title={t`New fleet action`}>
        <Connecting error={fleet.error} shape="list" />
      </Page>
    );
  }

  // What the plan will leave out, as the preview says it: a server that's offline, of a set of
  // more than one, and for an agent's upgrade, the control server and an agent at the version.
  const offline = targets.length > 1 ? targets.filter((s) => !connected(s)) : [];
  const control = action === "upgrade" ? targets.filter((s) => s.controlServer) : [];
  const current = action === "upgrade" && release ? targets.filter((s) => !s.controlServer && runs(s, release)) : [];
  const out = new Set([...offline, ...control, ...current].map((s) => s.id));
  const acting = targets.filter((s) => !out.has(s.id));
  const limitPools =
    acting.length > 1 &&
    (action === "docker" ||
      action === "reboot" ||
      action === "updates" ||
      (action === "unit" &&
        (unitVerb === "restart" || unitVerb === "stop") &&
        ["docker", "docker.service", "docker.socket"].includes(unitName.trim())));
  const batchSize = Number.parseInt(batch, 10) > 0 ? Number.parseInt(batch, 10) : 0;
  const pauseMinutes = Number.parseFloat(pause) > 0 ? Number.parseFloat(pause) : 0;
  const waves = waveSizes(
    acting.length,
    canary,
    batchSize,
    acting.some((s) => s.controlServer),
  );
  const unitOk = action !== "unit" || SERVICE_NAME.test(unitName.trim());
  // Each wave's servers, in the order the plan takes them, so every wave can name its own (#1049, F1).
  const waveServers = limitPools
    ? poolWaves(acting, canary, batchSize, Number(perPool) || 1)
    : splitWaves(acting, waves);
  const ready =
    acting.length > 0 &&
    unitOk &&
    (action !== "ssh" || rotation.ready) &&
    (!limitPools || validPoolLimit(perPool)) &&
    (action !== "docker" || (version === docker.selected && (!moveDocker || placement.data === true))) &&
    (action !== "upgrade" || release !== undefined);
  const plan: PlanInput = {
    servers: picked ?? (search.selector ? undefined : all.map((s) => s.id)),
    selector: picked ? "" : selectorText(selector.terms, selector.bad),
    rollout: create(FleetRolloutSchema, {
      noCanary: !canary,
      batchSize,
      ...(limitPools ? { perPool: Number(perPool) } : {}),
      keepGoing: !stopFirst,
      ...(pauseMinutes > 0 ? { pause: durationFromMs(Math.round(pauseMinutes * 60_000)) } : {}),
    }),
    action,
    rotation: rotation.request,
    version: docker.selected,
    everyUpdate,
    drainFirst: action === "docker" ? moveDocker : drainFirst && all.length > 1,
    unitName: unitName.trim(),
    unitAction: UNIT_ACTIONS[unitVerb],
  };

  return (
    <Page
      width="wide"
      title={t`New fleet action`}
      lead={t`Pick servers, an action and a rollout. Nothing runs until you apply the plan.`}
      actions={
        <RouterButtonLink to="/servers" variant="ghost">
          <Trans>Cancel</Trans>
        </RouterButtonLink>
      }
    >
      <div className="fleet-action">
        <div className="fleet-action-main">
          <Step number={1} title={t`Target`} sub={picked ? t`The servers you picked` : t`Servers whose labels match`}>
            <Target
              all={all}
              targets={targets}
              picked={picked}
              selector={selector}
              phone={phone}
              onSelector={(next) => {
                const text = selectorText(next.terms, next.bad);
                onSearch(text === "" ? {} : { selector: text }, { replace: true });
              }}
              onUseSelector={() => onSearch({}, { replace: true })}
            />
            <Leaving offline={offline} control={control} current={current} release={release} />
          </Step>
          <Step number={2} title={t`Action`} sub={t`What runs on each server`}>
            <Actions
              value={action}
              sshChoice={rotation.field}
              dockerSummary={docker.summary}
              dockerChoice={
                <>
                  {docker.options.length > 1 ? (
                    <SelectField
                      size="sm"
                      label={t`Docker version`}
                      value={version}
                      options={docker.options}
                      onChange={(e) => setVersion(e.target.value)}
                    />
                  ) : docker.read.isError ? (
                    <Button size="sm" onClick={() => docker.read.refetch()}>{t`Retry`}</Button>
                  ) : null}
                  {placement.data ? (
                    <Switch
                      checked={moveDocker}
                      onChange={setMoveDocker}
                      label={t`Move replicas off first`}
                      description={t`Replicas move to other servers before the first wave and don't move back`}
                    />
                  ) : moveDocker && !docker.read.isPending && !placement.isFetching ? (
                    <>
                      <span className="fleet-rollout-one">
                        {placement.isError || !placement.isSuccess
                          ? t`Dockwell couldn't check which replicas can move`
                          : t`No scheduled replica can move to a server outside this upgrade`}
                      </span>
                      <Button size="sm" onClick={() => setMoveDocker(false)}>{t`Plan without moving replicas`}</Button>
                    </>
                  ) : null}
                </>
              }
              onChange={setAction}
              release={release}
              targets={targets}
              current={current.length}
              // Which updates is the updates card's own choice, inside it (#800).
              updatesChoice={
                <SegmentedControl<"security" | "all">
                  label={t`Which updates`}
                  size="sm"
                  value={everyUpdate ? "all" : "security"}
                  onChange={(v) => setEveryUpdate(v === "all")}
                  options={[
                    { value: "security", label: t`Security updates` },
                    { value: "all", label: t`Every update` },
                  ]}
                />
              }
              rebootChoice={
                all.length > 1 ? (
                  <Switch
                    checked={drainFirst}
                    onChange={setDrainFirst}
                    label={t`Move replicas off first`}
                    description={t`Replicas move to other servers before the first wave and don't move back`}
                  />
                ) : null
              }
            />
            {action === "unit" ? (
              <div className="fleet-action-unit">
                {/* A pick of the services every targeted server has, as their System services tabs list them,
                    and any other name typed (#1049, F3). */}
                <TextField
                  label={t`System service`}
                  mono
                  placeholder={services[0] ?? "nginx.service"}
                  value={unitName}
                  onChange={(e) => setUnitName(e.target.value)}
                  spellCheck={false}
                  autoCapitalize="off"
                  autoComplete="off"
                  list={services.length > 0 ? servicesId : undefined}
                  hint={
                    services.length === 0
                      ? undefined
                      : shared.everyServer
                        ? plural(services.length, {
                            one: "Pick the # service every server here has, or type another",
                            other: "Pick one of the # services every server here has, or type another",
                          })
                        : // Read from only some of them, it can't say every server has these (#1049's review, L4).
                          t`Pick a service these servers run, or type another`
                  }
                  error={
                    unitName.trim() !== "" && !unitOk
                      ? t`That isn't a system service's name, such as nginx.service`
                      : undefined
                  }
                />
                {services.length > 0 ? (
                  <datalist id={servicesId}>
                    {services.map((name) => (
                      <option key={name} value={name} />
                    ))}
                  </datalist>
                ) : null}
                <SegmentedControl<UnitVerb>
                  label={t`What to do to it`}
                  value={unitVerb}
                  onChange={setUnitVerb}
                  options={[
                    { value: "restart", label: t`Restart` },
                    { value: "reload", label: t`Reload` },
                    { value: "start", label: t`Start` },
                    { value: "stop", label: t`Stop` },
                  ]}
                />
              </div>
            ) : null}
          </Step>
          <Step number={3} title={t`Rollout`} sub={t`How fast, and when to stop`}>
            <Rollout
              docker={action === "docker"}
              perPool={limitPools ? perPool : undefined}
              onPerPool={setPerPool}
              waves={waveServers}
              servers={acting.length}
              canary={canary}
              onCanary={required ? undefined : setCanary}
              batch={batch}
              onBatch={setBatch}
              auto={Math.ceil(acting.length / 4) || 1}
              pause={pause}
              onPause={setPause}
              stopFirst={stopFirst}
              onStopFirst={setStopFirst}
            />
          </Step>
        </div>
        <div className="fleet-side">
          <Summary
            acting={acting}
            waves={waveServers}
            selector={picked ? undefined : selectorText(selector.terms) || t`Every server`}
            leftOut={<Leaving offline={offline} control={control} current={current} release={release} short />}
            action={action}
            everyUpdate={everyUpdate}
            unitVerb={unitVerb}
            unitName={unitName.trim()}
            release={release}
            pauseMinutes={pauseMinutes}
            stopFirst={stopFirst}
            review={phone ? undefined : <ReviewPlan plan={plan} ready={ready} />}
          />
          <RecentFleetActions />
        </div>
        {/* On a phone, Review plan stays in reach above the tab bar, as a sheet's foot does (#1049, F4). */}
        {phone ? (
          <div className="fleet-action-foot">
            <ReviewPlan plan={plan} ready={ready} />
          </div>
        ) : null}
      </div>
    </Page>
  );
}

/** One numbered step of the form, as the mock numbers them: its title, what it's for, then what it holds. */
function Step({
  number,
  title,
  sub,
  children,
}: {
  number: number;
  title: string;
  sub: string;
  children: React.ReactNode;
}) {
  const id = useId();
  return (
    <section className="dw-panel fleet-step" aria-labelledby={id}>
      <div className="dw-panel-head fleet-step-head">
        <span className="fleet-step-number" aria-hidden="true">
          {number}
        </span>
        <h2 className="dw-panel-title" id={id}>
          {title}
        </h2>
        <span className="fleet-step-sub">{sub}</span>
      </div>
      <div className="dw-panel-body fleet-step-body">{children}</div>
    </section>
  );
}

/** The servers targeted: a selector over the fleet's labels, or those picked on Servers, then their tiles. */
function Target({
  all,
  targets,
  picked,
  selector,
  phone,
  onSelector,
  onUseSelector,
}: {
  all: readonly Server[];
  targets: readonly Server[];
  picked: string[] | undefined;
  selector: Selector;
  phone: boolean;
  onSelector: (next: Selector) => void;
  onUseSelector: () => void;
}) {
  const { t } = useLingui();
  const used = useMemo(() => fleetLabels(all), [all]);
  const tiles = useServerTiles(targets, false);
  // By region, as the mock groups them, once the servers have one; those without, last.
  const none = t`No region`;
  const groups = useMemo(() => {
    if (!used.has("region")) return undefined;
    const byId = new Map(tiles.map((tile) => [tile.id, tile]));
    const grouped = groupBy(targets, "region");
    if (grouped.length < 2 && grouped[0]?.value === undefined) return undefined;
    return grouped.map((g) => ({
      label: g.value ?? none,
      servers: g.servers.map((s) => byId.get(s.id)).filter((tile): tile is FleetServer => tile !== undefined),
    }));
  }, [used, tiles, targets, none]);
  const { terms, bad } = selector;
  const count = targets.length;
  const example = labelSuggestions(used)[0] ?? "region:eu";
  const matching = plural(count, { one: "# server matches", other: "# servers match" });
  return (
    <>
      {picked ? (
        <div className="fleet-target-picked">
          <span className="fleet-target-count">
            {plural(count, { one: "# server picked", other: "# servers picked" })}
          </span>
          <Button variant="ghost" size="sm" onClick={onUseSelector}>
            <Trans>Pick by labels instead</Trans>
          </Button>
        </div>
      ) : (
        <LabelChips
          label={t`Add a label to the selector`}
          icon="filter"
          chips={[
            ...terms.map((term) => ({
              text: termText(term),
              key: `${term.not ? "!" : ""}${term.key}`,
              value: term.hasValue ? term.value : undefined,
            })),
            ...bad.map((b) => ({ text: b.text, key: b.text, problem: b.problem })),
          ]}
          onAdd={(text) => {
            const term = parseTerm(text);
            if (isProblem(term)) return;
            onSelector({ terms: [...terms.filter((x) => termText(x) !== termText(term)), term], bad });
          }}
          onRemove={(i) =>
            onSelector(
              i < terms.length
                ? { terms: terms.filter((_, j) => j !== i), bad }
                : { terms, bad: bad.filter((_, j) => j !== i - terms.length) },
            )
          }
          check={(text) => {
            const term = parseTerm(text);
            return isProblem(term) ? term : undefined;
          }}
          suggestions={labelSuggestions(used)}
          // The labels the fleet uses, a click each (#800); a selector can only match what's there.
          quick={used.size > 0 ? quickLabels(used) : []}
          placeholder={
            phone ? t`label:value` : used.size > 0 ? t`Every server, or a label such as ${example}` : t`Every server`
          }
          after={<span className="label-chips-after">{matching}</span>}
        />
      )}
      {count > 0 && !groups && count <= NAMED_UP_TO ? (
        // A handful of servers reads by name, each with its state (#800); a fleet reads as tiles.
        <ul className="fleet-target-names" aria-label={t`Servers targeted`}>
          {tiles.map((tile) => (
            <li key={tile.id}>
              <StatusBadge status={tile.status} label={tile.name} />
            </li>
          ))}
        </ul>
      ) : count > 0 ? (
        <section className="fleet-target-tiles" aria-label={t`Servers targeted`}>
          <FleetGrid
            servers={groups ? undefined : tiles}
            groups={groups}
            legend={false}
            readout={false}
            picture={phone}
          />
        </section>
      ) : (
        <p className="fleet-target-none">
          {bad.length > 0 ? (
            <Trans>No server matches while the selector has a term it can't read</Trans>
          ) : (
            <Trans>No server matches</Trans>
          )}
        </p>
      )}
    </>
  );
}

/**
 * What the plan will leave out of the target, and why, in a line each. Short, under the Summary's
 * target, each says the server's state in the word every fleet screen has for it: "web-3 left out: down".
 */
function Leaving({
  offline,
  control,
  current,
  release,
  short = false,
}: {
  offline: readonly Server[];
  control: readonly Server[];
  current: readonly Server[];
  release: string | undefined;
  short?: boolean;
}) {
  const { t, i18n } = useLingui();
  const stateOf = useServerState();
  const list = (servers: readonly Server[]) =>
    new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(
      [...servers].sort((a, b) => a.name.localeCompare(b.name)).map((s) => s.name),
    );
  const lines: { icon: IconName; text: string }[] = [];
  if (short) {
    // One line for each reason, its servers by name; a state's word reads in lower case after the colon.
    const byWhy = new Map<string, Server[]>();
    const add = (why: string, server: Server) => byWhy.set(why, [...(byWhy.get(why) ?? []), server]);
    for (const s of offline) {
      add(serverStateKind(s.connection) === "waiting" ? "waiting" : stateOf(s).word.toLocaleLowerCase(i18n.locale), s);
    }
    for (const s of control) add(t`the control server`, s);
    if (release) for (const s of current) add(t`runs ${release} already`, s);
    for (const [key, servers] of byWhy) {
      const names = list(servers);
      const first = servers[0];
      const why =
        key === "waiting" && first
          ? servers.length === 1
            ? stateOf(first).word.toLocaleLowerCase(i18n.locale)
            : t`waiting for their agents`
          : key;
      lines.push({ icon: "minus", text: t`${names} left out: ${why}` });
    }
  } else if (offline.length > 0) {
    // Down, and waiting for their agents, apart, in the words every fleet screen has (#1049's review, M3).
    const down = offline.filter((s) => serverStateKind(s.connection) !== "waiting");
    const waiting = offline.filter((s) => serverStateKind(s.connection) === "waiting");
    if (down.length > 0) {
      const names = list(down);
      lines.push({
        icon: "clock",
        text:
          down.length === 1
            ? t`${names} is down, so it isn't in this change`
            : t`${names} are down, so they aren't in this change`,
      });
    }
    if (waiting.length > 0) {
      const names = list(waiting);
      lines.push({
        icon: "clock",
        text:
          waiting.length === 1
            ? t`${names} is waiting for its agent, so it isn't in this change`
            : t`${names} are waiting for their agents, so they aren't in this change`,
      });
    }
  }
  if (!short && control.length > 0) {
    const names = list(control);
    lines.push({ icon: "server", text: t`${names} is the control server, which upgrades by the install script on it` });
  }
  if (!short && current.length > 0 && release) {
    const names = list(current);
    lines.push({
      icon: "check",
      text: current.length === 1 ? t`${names} runs ${release} already` : t`${names} run ${release} already`,
    });
  }
  if (lines.length === 0) return null;
  return (
    <ul className={cx("fleet-target-leaving", short && "is-short")}>
      {lines.map((line) => (
        <li key={line.text}>
          <Icon name={line.icon} size={14} />
          <span>{line.text}</span>
        </li>
      ))}
    </ul>
  );
}

/** The actions as cards, one picked, each saying what it would do to this set. */
function Actions({
  value,
  onChange,
  release,
  targets,
  current,
  sshChoice,
  dockerSummary,
  dockerChoice,
  updatesChoice,
  rebootChoice,
}: {
  value: ActionKind;
  onChange: (next: ActionKind) => void;
  release: string | undefined;
  targets: readonly Server[];
  current: number;
  /** Which updates, shown inside the updates card while it's picked. */
  sshChoice: ReactNode;
  dockerSummary: string;
  dockerChoice: ReactNode;
  updatesChoice: React.ReactNode;
  /** Whether a reboot drains first, inside the reboot card while it's picked. */
  rebootChoice: React.ReactNode;
}) {
  const { t } = useLingui();
  const name = useId();
  const agents = targets.filter((s) => !s.controlServer).length;
  const upgradeSub = !release
    ? t`The control plane is a development build, so it has no release to upgrade agents to`
    : agents > 0 && current === agents
      ? plural(agents, { one: `It runs ${release} already`, other: `All # run ${release} already` })
      : t`To ${release}, the control plane's version, by its own install script`;
  const cards: { kind: ActionKind; title: string; sub: string; disabled?: boolean }[] = [
    {
      kind: "updates",
      title: t`Apply OS updates`,
      sub: t`The updates waiting on each server, as its Updates tab lists them`,
    },
    {
      kind: "unit",
      title: t`Act on a system service`,
      sub: t`Restart, reload, start or stop one service on each server`,
    },
    { kind: "ssh", title: t`Rotate an SSH key`, sub: t`Replace, add or remove a key for one account` },
    { kind: "docker", title: t`Upgrade Docker`, sub: dockerSummary },
    { kind: "upgrade", title: t`Upgrade the agent`, sub: upgradeSub, disabled: !release },
    {
      kind: "reboot",
      title: t`Reboot servers`,
      sub: t`Each wave's servers reboot together, and the next wave goes once they're back`,
    },
  ];
  return (
    <fieldset className="fleet-actions-cards">
      <legend className="dw-sr">{t`Action`}</legend>
      {cards.map((c) => (
        <div
          key={c.kind}
          className={cx("fleet-action-card", c.kind === value && "is-picked", c.disabled && "is-disabled")}
        >
          <label className="fleet-action-card-pick">
            <input
              type="radio"
              name={name}
              value={c.kind}
              checked={c.kind === value}
              disabled={c.disabled}
              onChange={() => onChange(c.kind)}
            />
            <span className="fleet-action-card-text">
              <span className="fleet-action-card-title">{c.title}</span>
              <span className="fleet-action-card-sub">{c.sub}</span>
            </span>
          </label>
          {c.kind === "ssh" && value === "ssh" ? <div className="fleet-action-card-choice">{sshChoice}</div> : null}
          {c.kind === "docker" && value === "docker" && dockerChoice ? (
            <div className="fleet-action-card-choice">{dockerChoice}</div>
          ) : null}
          {c.kind === "updates" && value === "updates" ? (
            <div className="fleet-action-card-choice">{updatesChoice}</div>
          ) : null}
          {c.kind === "reboot" && value === "reboot" && rebootChoice ? (
            <div className="fleet-action-card-choice">{rebootChoice}</div>
          ) : null}
        </div>
      ))}
    </fieldset>
  );
}

function validPoolLimit(value: string) {
  return Number(value) > 0 && Number(value) <= 4294967295;
}

/** The rollout: its waves drawn as they'd run, the canary, the batch, the pause, and when it stops. */
function Rollout({
  docker,
  perPool,
  onPerPool,
  waves,
  servers,
  canary,
  onCanary,
  batch,
  onBatch,
  auto,
  pause,
  onPause,
  stopFirst,
  onStopFirst,
}: {
  docker: boolean;
  perPool: string | undefined;
  onPerPool: (v: string) => void;
  /** Each wave's servers, in the order the plan takes them. */
  waves: readonly (readonly Server[])[];
  /** How many servers take a step, as the preview has it. */
  servers: number;
  canary: boolean;
  onCanary: ((on: boolean) => void) | undefined;
  batch: string;
  onBatch: (v: string) => void;
  /** The batch the control plane picks when it's left to it: a quarter of the servers, rounded up. */
  auto: number;
  pause: string;
  onPause: (v: string) => void;
  stopFirst: boolean;
  onStopFirst: (on: boolean) => void;
}) {
  const { t } = useLingui();
  const waveWords = useWaveWords();
  return (
    <div className="fleet-rollout">
      <div className="fleet-rollout-row is-waves">
        <span className="fleet-rollout-label">{t`Waves`}</span>
        {waves.length > 0 ? (
          <ol className="fleet-waves" aria-label={t`Waves`}>
            {waves.map((wave, i) => {
              const number = i + 1;
              return (
                // biome-ignore lint/suspicious/noArrayIndexKey: a wave is its place in the order
                <li key={i} className="fleet-wave" style={{ flexGrow: wave.length }}>
                  <span className="fleet-wave-rule">{t`Wave ${number}`}</span>
                  {/* Every wave names its servers, as many as fit, then how many more (#1049, F1). */}
                  <span className="fleet-wave-sub is-mono" title={wave.map((s) => s.name).join(", ")}>
                    {waveWords(wave)}
                  </span>
                </li>
              );
            })}
          </ol>
        ) : (
          <span className="fleet-rollout-one">
            {servers === 0 ? t`No server takes a step, so there are no waves` : t`One server is a set of one: no waves`}
          </span>
        )}
      </div>
      <div className="fleet-rollout-row is-switch">
        <span className="fleet-rollout-label">{t`Canary`}</span>
        {onCanary ? (
          <Switch checked={canary} onChange={onCanary} label={t`One server first, on its own`} />
        ) : (
          <span>{t`One server first, on its own`}</span>
        )}
      </div>
      <div className="fleet-rollout-row is-field">
        <span className="fleet-rollout-label">{t`Batch`}</span>
        <TextField
          aria-label={t`Servers in each wave`}
          className="fleet-rollout-number"
          inputMode="numeric"
          size="sm"
          placeholder={t`Auto: ${auto}`}
          value={batch}
          onChange={(e) => onBatch(e.target.value.replace(/\D/g, ""))}
          suffix={t`servers a wave`}
        />
      </div>
      {perPool !== undefined ? (
        <div className="fleet-rollout-row is-field">
          <span className="fleet-rollout-label">{t`At most`}</span>
          <TextField
            aria-label={t`Servers per pool per wave`}
            className="fleet-rollout-number"
            inputMode="numeric"
            size="sm"
            value={perPool}
            onChange={(e) => onPerPool(e.target.value.replace(/\D/g, ""))}
            suffix={t`per pool in a wave`}
            error={
              validPoolLimit(perPool)
                ? undefined
                : Number(perPool) > 4294967295
                  ? t`Enter a smaller limit to review the plan`
                  : t`Enter at least 1 server per pool to review the plan`
            }
          />
        </div>
      ) : null}
      <div className="fleet-rollout-row is-field">
        <span className="fleet-rollout-label">{t`Pause`}</span>
        <TextField
          aria-label={t`Minutes between waves`}
          className="fleet-rollout-number"
          inputMode="decimal"
          size="sm"
          placeholder="0"
          value={pause}
          onChange={(e) => onPause(e.target.value.replace(/[^\d.]/g, ""))}
          suffix={t`min between waves`}
        />
      </div>
      {!docker ? (
        <div className="fleet-rollout-row is-switch">
          <span className="fleet-rollout-label">{t`Stop if`}</span>
          <Switch
            checked={stopFirst}
            onChange={onStopFirst}
            label={t`A step fails`}
            description={
              stopFirst
                ? t`No server after it is touched`
                : t`Each server has its turn, and the change fails at the end`
            }
          />
        </div>
      ) : null}
    </div>
  );
}

interface PlanInput {
  rotation: ReturnType<typeof useRotation>["request"];
  version: string;
  servers: string[] | undefined;
  selector: string;
  rollout: FleetRollout;
  action: ActionKind;
  everyUpdate: boolean;
  drainFirst: boolean;
  unitName: string;
  unitAction: SystemServiceAction;
}

/** The servers of a wave by name, the first few, then how many more, as a line has room for. */
function useWaveWords(): (wave: readonly Server[]) => string {
  const { i18n } = useLingui();
  return (wave) => {
    const names = [...wave].sort((a, b) => a.name.localeCompare(b.name)).map((s) => s.name);
    if (names.length <= WAVE_NAMES) {
      return new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(names);
    }
    const shown = names.slice(0, WAVE_NAMES - 1).join(", ");
    const more = names.length - (WAVE_NAMES - 1);
    return plural(more, { one: `${shown} and # more`, other: `${shown} and # more` });
  };
}

/** How many servers a wave names before it counts the rest. */
const WAVE_NAMES = 3;

function dockerTarget(version: string) {
  return version.includes(".") ? { version } : { major: Number(version) };
}

// Preview the same greedy assignment as the engine. The plan also
// checks actual downtime, replicas, database pairs and domains.
export function poolWaves(servers: Server[], canary: boolean, batch: number, limit: number) {
  const result: Server[][] = [];
  const size = batch || Math.ceil(servers.length / 4);
  for (const server of servers) {
    const pool = server.labels["pool"];
    const wave = server.controlServer
      ? undefined
      : result.find(
          (w, i) =>
            (!canary || i > 0) &&
            w.length < size &&
            (pool === undefined || w.filter((s) => s.labels["pool"] === pool).length < limit),
        );
    if (wave) wave.push(server);
    else result.push([server]);
  }
  return result;
}

/** The servers that take a step split into the waves the rollout has, in the order the plan takes them. */
export function splitWaves(acting: readonly Server[], sizes: readonly number[]): Server[][] {
  if (sizes.length === 0) return acting.length > 0 ? [[...acting]] : [];
  const out: Server[][] = [];
  let at = 0;
  for (const n of sizes) {
    out.push(acting.slice(at, at + n));
    at += n;
  }
  return out;
}

/**
 * A plan's refusal in words, for a fleet action: "Can't plan OS updates on web-2: {reason}", never the
 * resource's kind or the server's ID, as the control plane's "can't plan on web-2: can't plan server.host
 * host in srv_…: {reason}" has them (#1049, F2). Any other error is left as it is.
 */
export function fleetPlanError(error: unknown, what: string): unknown {
  const err = ConnectError.from(error);
  const refused = planRefusal(err.rawMessage || err.message);
  if (!refused) return error;
  const { server, reason } = refused;
  return new ConnectError(
    i18n._(msg`Can't plan ${what} on ${server}: ${reason}`),
    err.code,
    err.metadata,
    err.details as ConstructorParameters<typeof ConnectError>[3],
    err.cause,
  );
}

/** Review plan: plans the action and opens its sheet, for whoever may plan it. */
function ReviewPlan({ plan, ready }: { plan: PlanInput; ready: boolean }) {
  const { t } = useLingui();
  const transport = useTransport();
  const sheet = useChangeSheet();
  const client = useMemo(() => createClient(ChangeService, transport), [transport]);
  const may = useMay();
  // Each action is its own method, which may ask more than the others (ADR 0094).
  const mayPlan = {
    updates: may(ChangeService.method.planInstallUpdates, { install: true }),
    unit: may(ChangeService.method.planSystemServiceAction, { install: true }),
    ssh: may(ChangeService.method.planSshKeyRotation, { install: true }),
    docker: may(ChangeService.method.planDockerUpgrade, { install: true }),
    upgrade: may(ChangeService.method.planAgentUpgrade, { install: true }),
    reboot: may(ChangeService.method.planReboot, { install: true }),
  };
  const allowed = mayPlan[plan.action];
  const [planning, setPlanning] = useState(false);
  // What a refusal says the plan was for.
  const what = {
    updates: t`OS updates`,
    unit: plan.unitName || t`a system service`,
    ssh: t`the SSH key rotation`,
    docker: t`the Docker upgrade`,
    upgrade: t`the agent's upgrade`,
    reboot: t`a reboot`,
  }[plan.action];
  const review = () => {
    setPlanning(true);
    sheet.open({
      kind: "plan",
      make: async (acceptDowntime = []) => {
        const set = {
          serverIds: plan.servers ?? [],
          selector: plan.servers ? "" : plan.selector,
          rollout: { ...plan.rollout, acceptDowntime },
        };
        try {
          switch (plan.action) {
            case "updates":
              return await client.planInstallUpdates({ ...set, all: plan.everyUpdate });
            case "unit":
              return await client.planSystemServiceAction({ ...set, name: plan.unitName, action: plan.unitAction });
            case "ssh":
              return await client.planSshKeyRotation({ ...set, ...plan.rotation });
            case "docker":
              return await client.planDockerUpgrade({
                ...set,
                ...dockerTarget(plan.version),
                drain: plan.drainFirst,
              });
            case "upgrade":
              return await client.planAgentUpgrade(set);
            case "reboot":
              return await client.planReboot({ ...set, drain: plan.drainFirst });
          }
        } catch (err) {
          throw fleetPlanError(err, what);
        } finally {
          setPlanning(false);
        }
      },
    });
  };
  return (
    <Button
      variant="primary"
      icon="commit"
      className="fleet-summary-review"
      loading={planning}
      disabled={!ready || !allowed.allowed}
      onClick={review}
      {...allowed.off}
    >
      <Trans>Review plan</Trans>
    </Button>
  );
}

/**
 * The summary beside the form: the servers the plan takes, by name, with what it leaves out
 * and why under them; the action; each wave's servers; then Review plan, where it isn't in
 * the phone's foot.
 */
function Summary({
  acting,
  waves,
  selector,
  leftOut,
  action,
  everyUpdate,
  unitVerb,
  unitName,
  release,
  pauseMinutes,
  stopFirst,
  review,
}: {
  /** The servers that take a step, in the plan's order. */
  acting: readonly Server[];
  waves: readonly (readonly Server[])[];
  /** The selector that picked them, or undefined for servers picked one by one. */
  selector: string | undefined;
  leftOut: ReactNode;
  action: ActionKind;
  everyUpdate: boolean;
  unitVerb: UnitVerb;
  unitName: string;
  release: string | undefined;
  pauseMinutes: number;
  stopFirst: boolean;
  review: ReactNode;
}) {
  const { t, i18n } = useLingui();
  const strings = useUIStrings();
  const waveWords = useWaveWords();
  const serverWords = strings.fleetGrid.servers(acting.length);
  const count = waves.length > 1 ? waves.length : 0;
  const waveCount = plural(count, { one: "# wave", other: "# waves" });
  const headline = count > 1 ? t`${serverWords} in ${waveCount}` : serverWords;
  // By name, whatever order they were picked in; past a dozen, how many, with the selector that picked them.
  const names = [...acting].sort((a, b) => a.name.localeCompare(b.name)).map((s) => s.name);
  const target =
    names.length === 0
      ? t`None`
      : names.length <= NAMED_UP_TO
        ? new Intl.ListFormat(i18n.locale, { style: "short", type: "unit" }).format(names)
        : (selector ?? serverWords);
  const service = unitName || "…";
  const unitWords = {
    restart: t`Restart ${service}`,
    reload: t`Reload ${service}`,
    start: t`Start ${service}`,
    stop: t`Stop ${service}`,
  }[unitVerb];
  const actionWords = {
    updates: everyUpdate ? t`Apply every OS update` : t`Apply OS security updates`,
    unit: unitWords,
    ssh: t`Rotate an SSH key`,
    docker: t`Upgrade Docker`,
    upgrade: release ? t`Upgrade the agent to ${release}` : t`Upgrade the agent`,
    reboot: t`Reboot`,
  }[action];
  return (
    <aside className="dw-panel fleet-summary" aria-label={t`Summary`}>
      <div className="dw-panel-head">
        <h2 className="dw-panel-title">{t`Summary`}</h2>
        <span className="fleet-summary-draft">{t`Draft`}</span>
      </div>
      <div className="dw-panel-body fleet-summary-body">
        <p className="fleet-summary-headline">{headline}</p>
        <dl className="fleet-summary-facts">
          <dt>{t`Target`}</dt>
          <dd>
            <span className="is-mono">{target}</span>
            {leftOut}
          </dd>
          <dt>{t`Action`}</dt>
          <dd className={action === "unit" ? "is-mono" : undefined}>{actionWords}</dd>
          <dt>{t`Waves`}</dt>
          <dd>
            {count > 1 ? (
              <ol className="fleet-summary-waves">
                {waves.map((wave, i) => (
                  // biome-ignore lint/suspicious/noArrayIndexKey: a wave is its place in the order
                  <li key={i} className="is-mono">
                    {waveWords(wave)}
                  </li>
                ))}
              </ol>
            ) : (
              t`None`
            )}
          </dd>
          <dt>{t`Pause`}</dt>
          <dd>{pauseMinutes > 0 ? t`${pauseMinutes} min between waves` : t`None`}</dd>
          <dt>{t`Stops`}</dt>
          <dd>{stopFirst ? t`On the first step that fails` : t`Never; fails at the end if any step did`}</dd>
        </dl>
        {review}
        <p className="fleet-summary-note">{t`The plan says what each server would do, before anything runs.`}</p>
      </div>
    </aside>
  );
}

/**
 * The names of the system services every one of a few servers has, as their System services tabs
 * list them, read once: a session watches 8 servers' at most, so past 4 it reads the first 4. Whether
 * that was every server that takes a step, so the field can say "every server" only then.
 */
function useSharedServices(targets: readonly Server[]): { names: string[]; everyServer: boolean } {
  const transport = useTransport();
  const live = targets.filter(connected);
  const ids = live
    .slice(0, SHARED_FROM)
    .map((s) => s.id)
    .sort();
  const read = useAnyQuery({
    queryKey: ["connect-query", { serviceName: ServerService.typeName, methodName: "SharedSystemServices" }, ids],
    enabled: ids.length > 0,
    retry: false,
    staleTime: 60_000,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      const client = createClient(ServerService, transport);
      const lists = await Promise.all(ids.map((serverId) => firstServices(client, serverId, signal)));
      const known = lists.filter((list): list is string[] => list !== undefined);
      const [first = [], ...rest] = known;
      return {
        names: first.filter((name) => rest.every((list) => list.includes(name))).sort((a, b) => a.localeCompare(b)),
        // Every server that takes a step was read: none past the first few, and no read failed.
        read: known.length,
      };
    },
  });
  const names = read.data?.names ?? [];
  return { names, everyServer: live.length <= SHARED_FROM && (read.data?.read ?? 0) === ids.length };
}

/** How many servers' system services the picker reads at most. */
const SHARED_FROM = 4;

/** The names of a server's system services, from the first list its watch sends, or undefined where it can't. */
async function firstServices(
  client: Client<typeof ServerService>,
  serverId: string,
  signal: AbortSignal,
): Promise<string[] | undefined> {
  const abort = new AbortController();
  const stop = () => abort.abort();
  signal.addEventListener("abort", stop);
  try {
    for await (const res of client.watchSystemServices({ serverId }, { signal: abort.signal })) {
      return (res.list?.services ?? []).map((service) => service.name);
    }
    return undefined;
  } catch {
    return undefined;
  } finally {
    signal.removeEventListener("abort", stop);
    abort.abort();
  }
}

/** How many fleet actions the panel lists. */
const RECENT = 5;
const RECENT_STALE_MS = 5 * 60_000;

/**
 * The fleet actions run lately, newest first, each a link to its change (#800): what
 * it did, on how many servers, by whom and when. Plans nobody applied aren't actions.
 */
function RecentFleetActions() {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  // The fleet actions that started, the newest five, as the control plane picks them before its limit: one
  // server is a set of one (ADR 0094), and a plan nobody applied isn't an action (ADR 0130).
  const changes = useAnyQuery({
    // Under ChangeService's own key, so sign-out drops it with the rest and a change applied reads it again
    // (#800's re-check, N1).
    queryKey: ["connect-query", { serviceName: ChangeService.typeName, methodName: "RecentFleetActions" }],
    retry: false,
    // A remount or the window's focus keeps what it read for a few minutes; a change applied still reads it
    // again, as its key is ChangeService's (#858's N3).
    staleTime: RECENT_STALE_MS,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      const client = createClient(ChangeService, transport);
      const res = await client.listChanges({ fleetActions: true, started: true, pageSize: RECENT }, { signal });
      return res.changes;
    },
  });
  const recent = changes.data ?? [];
  if (recent.length === 0) return null;
  return (
    <section className="dw-panel fleet-recent" aria-labelledby="fleet-recent-title">
      <div className="dw-panel-head">
        <h2 className="dw-panel-title" id="fleet-recent-title">
          {t`Recent fleet actions`}
        </h2>
        <Link to="/fleet-actions" className="fleet-recent-all">
          <Trans>All fleet actions</Trans>
        </Link>
      </div>
      <ul className="fleet-recent-list">
        {recent.map((c) => {
          // A list's row names its servers by wave, or by server with no waves (ADR 0130).
          const waves = c.plan?.rollout?.waves ?? [];
          const servers =
            waves.length > 0 ? waves.reduce((n, w) => n + w.serverIds.length, 0) : (c.plan?.servers.length ?? 0);
          const when = c.applyTime ?? c.createTime;
          const by = c.appliedBy?.name || c.proposedBy?.name || "";
          return (
            <li key={c.id} className={cx("fleet-recent-item", c.state === ChangeState.FAILED && "is-failed")}>
              <Link to="/changes/$changeId" params={{ changeId: c.id }} className="fleet-recent-summary">
                {c.summary}
              </Link>
              <span className="fleet-recent-meta">
                {[
                  by,
                  plural(servers, { one: "# server", other: "# servers" }),
                  c.state === ChangeState.FAILED ? t`failed` : c.state === ChangeState.APPLYING ? t`running` : "",
                ]
                  .filter(Boolean)
                  .join(" · ")}
              </span>
              {when ? (
                <time className="fleet-recent-when" dateTime={timestampDate(when).toISOString()}>
                  {formatDay(timestampDate(when), i18n.locale)}
                </time>
              ) : null}
            </li>
          );
        })}
      </ul>
    </section>
  );
}
