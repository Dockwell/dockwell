// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  CatalogDatabaseBlock,
  type CatalogNeedOption,
  CatalogNeedOptionSchema,
  type CatalogNeedReach,
  type CatalogPart,
  CatalogService,
  type Change,
  ChangeState,
  type Companion,
  Connection,
  type ConnectionInfo,
  DatabaseService,
  Engine,
  type HostAccess,
  HostAccessKind,
  type Input,
  InputType,
  type Need,
  RestartPolicy,
  ServerService,
  UpdateService,
} from "@dockwell/api";
import {
  Advanced,
  Button,
  Callout,
  CopyButton,
  cx,
  Glyph,
  Icon,
  Loading,
  PHONE_QUERY,
  type PlanChange,
  PlanDiff,
  type PlanResource,
  type PortCheck,
  PortField,
  SelectField,
  Sheet,
  Skeleton,
  SkeletonField,
  STATUS,
  Switch,
  Tag,
  TextField,
  TONE,
  useMediaQuery,
  useUIStrings,
  validPortNumber,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link, useNavigate } from "@tanstack/react-router";
import { type FormEvent, type ReactNode, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { methodCommand } from "../../lib/cli";
import { reasonOf, sentence } from "../../lib/errors";
import { useHandOn } from "../../lib/handOn";
import { RouterButtonLink } from "../../lib/links";
import { onApple } from "../../lib/platform";
import { portRefusal, SERVICE_NAME, tidyMessage } from "../apps/app";
import { RunsOnField } from "../apps/NewAppSheet";
import { useProjectPage } from "../apps/projectPage";
import { validCpus, validMemory } from "../apps/specEdit";
import { usePlaces } from "../apps/useServices";
import { useAppWords } from "../apps/words";
import { useMay } from "../auth/may";
import { useSignedInUser } from "../auth/useAuthState";
import { type Opening, PlanView, useChangeSheet } from "../changes/ChangeSheet";
import { asGoodAsRoot } from "../changes/plan";
import { ConnectionSheet } from "../connections/ConnectionSheet";
import { useConnectionSharingPlan } from "../connections/useConnectionSharingPlan";
import { useConnections } from "../connections/useConnections";
import { AddServerSheet, useJoinStart } from "../servers/AddServerSheet";
import { UpgradeAgentLink, useAgentBehind, useMayUpgradeAgents } from "../servers/AgentUpdate";
import { lentRangeOf, type PortHolder, useServerPorts } from "../servers/ports";
import type { ServerSummary } from "../servers/server";
import { ServerStateFixButton, useServerState } from "../servers/serverState";
import { useFleet, useFleetView } from "../servers/useFleet";
import { RefLink } from "../shell/RefLink";
import { CopyAsCommand } from "../system/CopyCommand";
import { Facts, useEntryFacts } from "./access";
import { unfitOn } from "./architectures";
import { type EngineGroup, groupOf } from "./engines";
import { nextFree } from "./freeName";
// The form is New app's, so its fields sit apart the same way, however the sheet is reached.
import { useInstallDomain } from "./InstallDomain";
import { projectLink } from "./media";
import { NeedOptionCard } from "./NeedOptionCard";
import {
  ENGINE_ENTRY_IDS,
  engineEntryId,
  engineName,
  entriesFor,
  keepsApart,
  needsRequest,
  optionsByNeed,
  pickedWay,
  takesLine,
  unavailable,
} from "./needs";
import { type OwnFault, ownFault, ownRule, strongValue } from "./ownSecret";
import { isConnected, isMail, StorageNeed } from "./StorageNeed";
import { inputLabel, stranger, useEntryWords, useOrigins, useSourceNames } from "./useCatalog";
import "../apps/Apps.css";
// Its lines and the engine picker, wherever the sheet opens: on the Databases page too, which loads no catalog page.
import "./Catalog.css";

/** A label as it reads inside a sentence: "Adminer port" is "adminer port", while "API key" keeps its capitals. */
const inSentence = (label: string) =>
  /^[A-Z][a-z]*(\s|$)/.test(label) ? label.charAt(0).toLowerCase() + label.slice(1) : label;

/** How long a typed name rests before the control plane is asked whether it's free. */
const NAME_SETTLES_MS = 300;

/** Whether a name is free, as its field says beside it. Before: a project had it, whose data may come back. */
type NameState = "checking" | "free" | "taken" | "before";

/** Whether a person gives an input: Dockwell makes one that generates. */
const asked = (input: Input) => input.generate === 0;

/** What a person sets of a service's limits and restarts, in place of its entry's. */
interface Limit {
  cpus?: string;
  memory?: string;
  restart?: RestartPolicy;
}

const RESTARTS = [RestartPolicy.UNLESS_STOPPED, RestartPolicy.ALWAYS, RestartPolicy.ON_FAILURE, RestartPolicy.NO];

/** When Docker restarts a part as its entry has it, where unset is the driver's default. */
const entryRestart = (part: CatalogPart) =>
  part.restart === RestartPolicy.UNSPECIFIED ? RestartPolicy.UNLESS_STOPPED : part.restart;

/**
 * Install from the catalog (Catalog-Install), defaults first: the newest version,
 * a name that's free, the server, a free port for each it publishes and the
 * folders it reads, each a line with Change, and what only a person has as a
 * field. The rest, what it generates, what it installs and the CLI command, is
 * under Advanced. Nothing runs until the plan applies, and a password no one
 * types is made and sealed by the control plane, so it's never here. Once it
 * applies, it leads to where what it made is used: a database's page, with how
 * to connect, or the app's. Given engines, it's New database: the engine is the
 * first line, one choice for each engine, then its version, with the catalog each
 * comes from, the default first, and picking another keeps the sheet open.
 */
export function InstallSheet({
  id,
  catalog = "",
  onClose,
  engines,
  onBack,
}: {
  id: string;
  /** The catalog to install it from, by its source's name, where several have it; empty is the one it's listed from. */
  catalog?: string;
  onClose: () => void;
  /** The engines to pick from, for New database on the Databases page. */
  engines?: { groups: readonly EngineGroup[]; onPick: (id: string) => void };
  /** Goes back to what it took the place of, such as the catalog's search in New app. */
  onBack?: () => void;
}) {
  const { t, i18n } = useLingui();
  const hand = useHandOn();
  const words = useAppWords();
  // Installing makes a project of its own, which is an admin's (ADR 0049): off, with why, for anyone else.
  const mayInstall = useMay()(CatalogService.method.installCatalogEntry);
  // Where no server can take the app, adding one is the way on, here, as the form
  // keeps what's typed and offers the new server once its agent says what it is (#771).
  const mayAddServer = useMay()(ServerService.method.createJoinTicket);
  const [addingServer, setAddingServerHere] = useState(false);
  const join = useJoinStart();
  // The ticket starts in the click itself, so its passkey may be asked for there (#800).
  const setAddingServer = (open: boolean) => {
    if (open) join.start();
    setAddingServerHere(open);
  };
  const phone = useMediaQuery(PHONE_QUERY);
  const transport = useTransport();
  const navigate = useNavigate();
  const { fleet, servers, only } = useFleetView();
  const controlServer = servers?.find((s) => s.control);
  const client = useMemo(() => createClient(CatalogService, transport), [transport]);
  // Picking another version or engine keeps the sheet as it is while that one is read,
  // rather than emptying it; nothing is planned until it has been (#723).
  const got = useQuery(
    CatalogService.method.getCatalogEntry,
    { id, catalog },
    { placeholderData: (previous) => previous },
  );
  // Where a need nothing here can make yet could be met: the catalog's entries for its engines.
  const listed = useQuery(CatalogService.method.listCatalogEntries, { ids: [...ENGINE_ENTRY_IDS] }).data?.entries;
  const catalogIds = useMemo(() => new Set((listed ?? []).map((e) => e.id)), [listed]);
  const entry = got.data?.entry;
  const entryWords = useEntryWords()(entry);
  const email = useSignedInUser()?.email ?? "";
  // The services it may leave out, such as a database's admin tool (ADR 0076): each a
  // switch, off or on as its entry says until someone turns it, with its inputs and notes
  // only while it's on.
  const companions = entry?.companions ?? [];
  const [turned, setTurned] = useState<Readonly<Record<string, boolean>>>({});
  const isOn = (c: Companion) => turned[c.service] ?? c.on;
  const companionInput = new Set(companions.flatMap((c) => c.inputs));
  const leftOut = new Set(companions.filter((c) => !isOn(c)).flatMap((c) => c.inputs));
  const offServices = new Set(companions.filter((c) => !isOn(c)).map((c) => c.service));
  const fields = (entry?.inputs ?? []).map((input) => ({ ...input, label: inputLabel(input, i18n) }));
  const inputs = fields.filter((input) => asked(input) && !leftOut.has(input.name));
  const generated = fields.filter((input) => !asked(input));

  // Kept apart from what the control plane suggests, so a value typed stays when it reads again.
  const [typed, setTyped] = useState<Readonly<Record<string, string>>>({});
  const [typedName, setTypedName] = useState<string>();
  // A person's own value for a secret Dockwell would generate, by its name: there once they choose to set one.
  const [own, setOwn] = useState<Readonly<Record<string, string>>>({});
  const [chosenServers, setChosenServers] = useState<readonly string[]>([]);
  // How each need is met, by its name, as someone picked it: its first option until they do (ADR 0084).
  const [needPicks, setNeedPicks] = useState<Readonly<Record<string, string>>>({});
  // Where a need met new runs, by its name, for an app on several servers: the one Dockwell ranks first until
  // someone picks another (ADR 0134).
  const [needServers, setNeedServers] = useState<Readonly<Record<string, string>>>({});
  // The defaults someone pressed Change on, which show as their fields from then on.
  const [changing, setChanging] = useState<ReadonlySet<string>>(new Set());
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  // The entry picked now, so a plan asked for another one, before the pick changed, is dropped.
  const picked = useRef(id);
  picked.current = id;
  const [failure, setFailure] = useState<string>();
  const [nameError, setNameError] = useState<string>();
  const [serversError, setServersError] = useState<string>();
  const [limits, setLimits] = useState<Readonly<Record<string, Limit>>>({});
  // The plan under review takes this sheet over, and Cancel brings the form back as it was.
  const [plan, setPlan] = useState<Opening>();
  const change = (key: string) => setChanging((was) => new Set(was).add(key));
  // A connection an install admin adds for a storage need, by the need's name: the
  // sheet that adds it stands in for this one until it's saved (ADR 0099).
  const [addingFor, setAddingFor] = useState<string>();
  const connections = useConnections();
  const connectionSharingPlan = useConnectionSharingPlan();
  // Another engine starts from its own defaults.
  const [shown, setShown] = useState(id);
  if (shown !== id) {
    setShown(id);
    setTyped({});
    setTypedName(undefined);
    setOwn({});
    setTurned({});
    setNeedPicks({});
    setNeedServers({});
    setChanging(new Set());
    setFailure(undefined);
    setNameError(undefined);
  }

  // What's free is read on the servers it will run on: the one there is, or those chosen.
  const onlyId = only?.id;
  const serverIds = useMemo(
    () => (fleet ? [...chosenServers] : onlyId ? [onlyId] : []),
    [fleet, chosenServers, onlyId],
  );
  const ports = useServerPorts(serverIds);
  const holderName = (holder: PortHolder) => (holder.kind === "proxy" ? t`Dockwell's proxy` : holder.name);

  // An email it asks for, such as for an owner's account, starts as yours.
  const suggested = (input: Input) => got.data?.values[input.name] || (input.type === InputType.EMAIL ? email : "");
  const portInputs = inputs.filter((input) => input.type === InputType.PORT);
  // Each port nobody typed takes the first free one from what the control plane
  // suggests, past what the server holds and the ports above it, so no two take one.
  const freePorts: Record<string, string> = {};
  if (ports.ready) {
    const taken = portInputs.flatMap((input) => {
      const v = typed[input.name];
      return v !== undefined && validPortNumber(v) ? [Number(v)] : [];
    });
    for (const input of portInputs) {
      if (typed[input.name] !== undefined) continue;
      const from = Number(suggested(input) || input.defaultValue);
      const free = ports.free(validPortNumber(String(from)) ? from : undefined, false, taken);
      freePorts[input.name] = String(free);
      taken.push(free);
    }
  }
  const value = (input: Input) => typed[input.name] ?? freePorts[input.name] ?? suggested(input);
  // The ports the others take, which this one can't.
  const othersOf = (input: Input) =>
    portInputs
      .filter((other) => other.name !== input.name && validPortNumber(value(other)))
      .map((other) => Number(value(other)));
  const portCheck = (input: Input): PortCheck => ports.check(value(input), false, holderName, othersOf(input));
  // A port typed in the range the servers lend to outgoing connections is theirs to
  // keep, with a line that says so (#688).
  const targets = (servers ?? []).filter((s) => serverIds.includes(s.id));
  const lentWarning = (input: Input): string | undefined => {
    const typedPort = typed[input.name];
    if (typedPort === undefined || !validPortNumber(typedPort)) return undefined;
    const range = lentRangeOf(Number(typedPort), targets);
    if (!range) return undefined;
    const [low, high] = range;
    return t`In ${low} to ${high}, which the server lends to outgoing connections, so one may hold it as the app starts`;
  };

  // The folders on the server its parts read, by the input that names each, such as for media.
  const folders = new Set((got.data?.parts ?? []).flatMap((part) => Object.values(part.pathInputs)));
  // On top: a default with a line of its own, and what only a person has. Under Advanced: the rest.
  const onTop = (input: Input) =>
    input.type === InputType.PORT ||
    input.type === InputType.EMAIL ||
    folders.has(input.name) ||
    (!input.optional && suggested(input) === "");
  // A companion's inputs sit under its switch.
  const top = inputs.filter((input) => onTop(input) && !companionInput.has(input.name));
  const more = inputs.filter((input) => !onTop(input) && !companionInput.has(input.name));

  // What each part may use and when it restarts: the entry's, unless someone changed it.
  const parts = (got.data?.parts ?? []).filter((part) => !offServices.has(part.service));
  const cpusOf = (part: CatalogPart) => limits[part.service]?.cpus ?? part.cpus;
  const memoryOf = (part: CatalogPart) => limits[part.service]?.memory ?? part.memory;
  const restartOf = (part: CatalogPart) => limits[part.service]?.restart ?? entryRestart(part);
  const limitErrors = (part: CatalogPart) => {
    const cpus = cpusOf(part).trim();
    const memory = memoryOf(part).trim();
    return {
      cpus: cpus === "" || validCpus(cpus) ? undefined : t`Use a number of CPUs above 0, such as 0.5 or 2.`,
      memory: memory === "" || validMemory(memory) ? undefined : t`Use an amount from 6M, such as 512M or 2G.`,
    };
  };
  // The first limit that's wrong, which the footer names, as Advanced may be closed over it.
  const badPart = parts.find((part) => {
    const errors = limitErrors(part);
    return errors.cpus !== undefined || errors.memory !== undefined;
  });
  const limitsInvalid = badPart !== undefined;
  const badService = badPart?.service ?? "";
  const setLimit = (part: CatalogPart, next: Limit) =>
    setLimits((was) => ({ ...was, [part.service]: { ...was[part.service], ...next } }));
  // Only what differs from the entry goes in the request, so the plan and the command say no more.
  const tuned = <T,>(of: (part: CatalogPart) => T, entryOf: (part: CatalogPart) => T, given: (value: T) => boolean) =>
    Object.fromEntries(
      parts.flatMap((part) => {
        const v = of(part);
        return given(v) && v !== entryOf(part) ? [[part.service, v]] : [];
      }),
    );
  const memory: Record<string, string> = tuned(
    (part) => memoryOf(part).trim(),
    (part) => part.memory,
    (v) => v !== "",
  );
  const cpus: Record<string, string> = tuned(
    (part) => cpusOf(part).trim(),
    (part) => part.cpus,
    (v) => v !== "",
  );
  const restart: Record<string, RestartPolicy> = tuned(restartOf, entryRestart, () => true);

  const name = (typedName ?? got.data?.project ?? "").trim();
  const nameIsDefault = name === (got.data?.project ?? "");
  // A name typed is checked as it's typed: against the projects there are at once, and
  // then by the control plane, which knows the names used before and the next that's free.
  const places = usePlaces();
  const [settled, setSettled] = useState(name);
  useEffect(() => {
    const timer = setTimeout(() => setSettled(name), NAME_SETTLES_MS);
    return () => clearTimeout(timer);
  }, [name]);
  const nameValid = name !== "" && SERVICE_NAME.test(name);
  const nameAsked = nameValid && !nameIsDefault && settled === name;
  const nameRead = useQuery(
    CatalogService.method.getCatalogEntry,
    { id, catalog, project: settled },
    { enabled: nameAsked },
  );
  const nameAnswer = nameAsked ? nameRead.data?.project : undefined;
  const nameHere = places.projects.includes(name);
  const nameState: NameState | undefined =
    !nameValid || got.data === undefined
      ? undefined
      : nameIsDefault
        ? "free"
        : nameHere
          ? "taken"
          : nameAnswer === undefined
            ? "checking"
            : nameAnswer === name
              ? "free"
              : "before";
  // The next that's free: the control plane's, or until it answers, the next the projects here leave.
  const nameNext =
    nameState === "taken" || nameState === "before" ? (nameAnswer ?? nextFree(name, places.projects)) : undefined;
  const nameTaken = nameState === "taken" || nameState === "before";
  // What it says of itself, as state, beside its defaults; how it signs in is under Advanced.
  // Before it's installed, the sheet says what it is, not what to do next: the sign-in is
  // its generated lines below, and its first steps wait for its page.
  // A need is picked here, in its own row, so its fact isn't said again.
  const facts = useEntryFacts(entry).filter(
    (f) => f.key !== "sign-in" && f.key !== "first" && !f.key.startsWith("need-"),
  );
  const nameOpen = changing.has("name") || nameError !== undefined;
  // A default shows as its field once someone changes it, and from the start when there's no default to show.
  const open = (input: Input) => changing.has(input.name) || suggested(input) === "";
  const missing = inputs.find((input) => !input.optional && value(input).trim() === "");
  const nameInvalid = !nameValid;
  // An own value chosen and left empty is one to give; one the app won't take is one to fix.
  const ownEmpty = generated.find((input) => own[input.name] === "");
  const ownWrong = generated.find(
    (input) =>
      own[input.name] !== undefined &&
      own[input.name] !== "" &&
      ownFault(ownRule(input), own[input.name] ?? "") !== undefined,
  );
  // Where it comes from decides what the sheet says of it, so a plan waits until that's read.
  const origins = useOrigins();
  const named = useSourceNames();
  const hasOwnCatalog = origins.data?.sources.some((s) => s.own) ?? false;
  const ownEngineEntry = (engine: Engine) => {
    const id = engineEntryId(engine);
    if (!id || !catalogIds.has(id) || !origins.data || stranger(origins.origins, id)) return undefined;
    return { id, catalog: origins.origins.get(id)?.name };
  };
  // The catalog it installs from, the one picked or the one it's listed from, when it's another catalog than Dockwell's own (ADR 0077).
  const pickedSource = catalog ? origins.data?.sources.find((s) => s.name === catalog) : undefined;
  const source = catalog ? (pickedSource?.own ? undefined : catalog) : stranger(origins.origins, id)?.name;
  // What the app needs from outside its own containers, each met by a new one beside it for now.
  const needs = entry?.needs ?? [];
  // A connection an install admin added from the sheet reaches no project yet, so the
  // entry doesn't offer it: it's this install's to pick, whose plan gives it the
  // project it makes (ADR 0099).
  const [added, setAdded] = useState<Readonly<Record<string, string>>>({});
  const needOptions = optionsByNeed([
    ...(got.data?.needs ?? []),
    ...Object.entries(added)
      .filter(([need, name]) => !(got.data?.needs ?? []).some((o) => o.need === need && o.connection === name))
      .map(([need, name]) =>
        create(CatalogNeedOptionSchema, {
          need,
          choice: `connection:${name}`,
          connection: name,
          connectionLabel: connections.data?.connections.find((c) => c.name === name)?.displayName ?? "",
        }),
      ),
  ]);
  // The way each need is met: the one picked, or the first new one. A server is shared
  // only because someone picked it (ADR 0084).
  const pickOf = (name: string) =>
    pickedWay(
      needOptions.get(name) ?? [],
      needPicks[name],
      needs.some((n) => n.name === name && isMail(n)),
    );
  // The needs met new beside an app placed on several servers, whose database runs on one of them (ADR 0134).
  const spreadNeeds =
    fleet && chosenServers.length > 1
      ? needs.filter((need) => !isConnected(need) && pickOf(need.name) !== undefined && !pickOf(need.name)?.service)
      : [];
  const needServersAsked = Object.fromEntries(
    spreadNeeds.flatMap((need) => {
      const on = needServers[need.name];
      return on && chosenServers.includes(on) ? [[need.name, on] as const] : [];
    }),
  );
  const unmet = needs.find((need) => pickOf(need.name) === undefined);
  const unmetShares = unmet !== undefined && (needOptions.get(unmet.name) ?? []).some((o) => !unavailable(o));
  // Where it runs, as its catalog says: a server of another architecture, or one that
  // hasn't said its own yet, can't be chosen, and the only server's says why it can't
  // go there (ADR 0102). The control plane refuses the same.
  const runsOn = entry?.architectures ?? [];
  const unfitWords = (why: string | undefined) =>
    why === undefined ? undefined : why === "unknown" ? t`Architecture not known yet` : why;
  const onlyUnfit = !fleet && only ? unfitOn(runsOn, only) : undefined;
  const onlyName = only?.name ?? "";
  const or = t`or`;
  const archList = runsOn.join(` ${or} `);
  const runsOnHint = runsOn.length > 0 ? t`Runs on ${archList} alone.` : undefined;
  const fitting = (servers ?? []).filter((s) => unfitOn(runsOn, s) === undefined).map((s) => s.id);
  // A fleet where no server can take it says so, and plans nothing (#570's arm64
  // review, M5).
  const noneFit = fleet && runsOn.length > 0 && (servers ?? []).length > 0 && fitting.length === 0;
  const runsOnKey = runsOn.join(" ");
  // A server chosen before the app's architectures were read, which it can't run on,
  // is chosen no longer.
  // biome-ignore lint/correctness/useExhaustiveDependencies: runsOnKey stands for runsOn
  useEffect(() => {
    setChosenServers((chosen) => {
      const kept = chosen.filter((s) => fitting.includes(s));
      return kept.length === chosen.length ? chosen : kept;
    });
  }, [runsOnKey, servers]);
  const ready =
    entry !== undefined &&
    onlyUnfit === undefined &&
    !noneFit &&
    !got.isPlaceholderData &&
    !unmet &&
    origins.data !== undefined &&
    !origins.error &&
    !nameInvalid &&
    !nameTaken &&
    !missing &&
    !ownEmpty &&
    !ownWrong &&
    !limitsInvalid;
  const app = entry?.name ?? id;
  const webService = entry?.web?.service ?? "";
  // Its domain, led with, as #819's sheets ask it, planned with the install (#792).
  const fleetState = useFleet();
  const domainServerId = fleet ? (chosenServers[0] ?? "") : (only?.id ?? "");
  const domainServer =
    fleetState.status === "connecting" ? undefined : fleetState.servers.find((s) => s.id === domainServerId);
  const [waitingDomain, setWaitingDomain] = useState(false);
  const domain = useInstallDomain({
    server: domainServer,
    suggest: name,
    enabled: webService !== "" && !engines,
    onPlan: (opening) => setPlan({ ...opening, onDone: () => setPlan(undefined), onClose: () => setPlan(undefined) }),
  });
  const missingLabel = (missing ?? ownEmpty)?.label ?? "";
  const unmetWord = unmet ? inSentence(unmet.label) : "";
  const wrongLabel = ownWrong?.label ?? "";
  const license = entry?.appLicense ?? "";
  const values = {
    ...Object.fromEntries(inputs.map((input) => [input.name, value(input).trim()])),
    ...Object.fromEntries(Object.entries(own).filter(([, v]) => v !== "")),
  };
  const ownCount = generated.filter((input) => own[input.name] !== undefined).length;

  // The same install from the CLI: what differs from what it would pick, with a typed secret from your environment.
  const secrets = new Set([
    ...inputs.filter((input) => input.type === InputType.SECRET).map((input) => input.name),
    ...Object.keys(own),
  ]);
  const command = entry
    ? methodCommand(
        CatalogService.method.installCatalogEntry,
        {
          id,
          project: name !== got.data?.project ? name : "",
          values: Object.fromEntries(
            Object.entries(values).filter(([key, v]) => v !== "" && v !== (got.data?.values[key] ?? "")),
          ),
          servers: fleet ? [...chosenServers] : [],
          memory,
          cpus,
          restart,
          companions: Object.fromEntries(companions.filter((c) => isOn(c) !== c.on).map((c) => [c.service, isOn(c)])),
          needs: needsRequest(needs, needOptions, needPicks, true),
          needServers: needServersAsked,
        },
        (_path, key) => !secrets.has(key),
      )
    : "";
  const summary = [
    ...more.filter((input) => value(input).trim() !== "").map((input) => `${input.label} ${value(input).trim()}`),
    ...(generated.length > ownCount
      ? [plural(generated.length - ownCount, { one: "# secret generated", other: "# secrets generated" })]
      : []),
    ...(ownCount > 0 ? [plural(ownCount, { one: "# secret of your own", other: "# secrets of your own" })] : []),
    // The parts someone set a limit or a restart for, as what they set.
    ...parts.flatMap((part) => {
      const set = [
        cpus[part.service] ? t`${cpus[part.service]} vCPU` : "",
        memory[part.service] ?? "",
        restart[part.service] !== undefined ? words.restart(restart[part.service] as RestartPolicy) : "",
      ].filter(Boolean);
      return set.length > 0 ? [`${part.service} ${set.join(", ")}`] : [];
    }),
    ...parts.map((part) => part.image),
  ].join(" · ");

  // The upgrade of another app's install that lets its server be shared, planned over
  // the sheet; once it's applied, the sheet asks again what can meet each need.
  const upgradeFor = (option: CatalogNeedOption) =>
    setPlan({
      kind: "plan",
      make: () => client.upgradeCatalogInstall({ id: option.upgradeInstall }),
      onDone: () => {
        setPlan(undefined);
        void got.refetch();
      },
      doneLabel: t`Back to ${app}`,
      onClose: () => {
        setPlan(undefined);
        void got.refetch();
      },
    });

  const shareConnection = (connection: ConnectionInfo) =>
    setPlan({
      ...connectionSharingPlan(connection, true),
      doneLabel: t`Back to ${app}`,
      onClose: () => {
        setPlan(undefined);
        void connections.refetch();
        void got.refetch();
      },
    });

  const review = (planned: Change | undefined) => {
    const service = (name: string) =>
      planned?.plan?.resources.find((r) => r.resource?.kind === "service" && r.resource.name === name);
    // A database lands on its own page, with how to connect, rather than on the tool beside it.
    const database = entry?.category === "databases" ? got.data?.parts.find((p) => p.database)?.service : undefined;
    const lands = database ? service(database) : undefined;
    const opens = service(webService);
    setPlan({
      kind: "plan",
      make: () => Promise.resolve({ change: planned }),
      retryLabel: t`Edit and try again`,
      onDone: onClose,
      ...(lands || opens ? { doneLabel: t`Open ${app}` } : { doneLabel: t`Show the apps` }),
      onClose: (after) => {
        // Cancelled, or it failed and came back as it was: back to the form, as you left it.
        if (
          !after ||
          after.state === ChangeState.PLANNED ||
          after.state === ChangeState.DISCARDED ||
          after.state === ChangeState.FAILED
        ) {
          if (after?.state === ChangeState.FAILED) setFailure(tidyMessage(after.error));
          setPlan(undefined);
          return;
        }
        // Undone in the same sheet, it has no page to open.
        if (after.reverts !== "") void navigate({ to: "/apps" });
        else if (lands) void navigate({ to: "/databases/$serviceId", params: { serviceId: lands.id } });
        else if (opens) void navigate({ to: "/apps/$serviceId", params: { serviceId: opens.id } });
        else void navigate({ to: "/apps" });
      },
    });
  };

  const submit = async (event?: FormEvent) => {
    event?.preventDefault();
    if (busy || !ready) return;
    setFailure(undefined);
    setNameError(undefined);
    if (fleet && chosenServers.length === 0) {
      setServersError(t`Choose where it runs.`);
      return;
    }
    const wanted = domain.ask();
    // Review plan pressed while Cloudflare is read goes on once it has.
    if (wanted.kind === "reading") {
      setWaitingDomain(true);
      return;
    }
    if (wanted.kind === "fix") return;
    setBusy(true);
    const asked = id;
    try {
      const res = await client.installCatalogEntry({
        id,
        catalog,
        project: name,
        values,
        servers: [...chosenServers],
        memory,
        cpus,
        restart,
        companions: Object.fromEntries(companions.map((c) => [c.service, isOn(c)])),
        needs: needsRequest(needs, needOptions, needPicks),
        needServers: needServersAsked,
        ...(wanted.kind === "route" ? { route: wanted.route } : {}),
      });
      if (picked.current !== asked) return;
      review(res.change);
    } catch (err) {
      if (picked.current !== asked) return;
      if (reasonOf(err) === "project_exists") {
        setNameError(sentence(err));
        change("name");
      } else setFailure(portRefusal(sentence(err)) ?? sentence(err));
    } finally {
      setBusy(false);
    }
  };

  // biome-ignore lint/correctness/useExhaustiveDependencies: submit reads the state this runs on, and is new each render
  useEffect(() => {
    if (waitingDomain && !domain.reading) {
      setWaitingDomain(false);
      void submit();
    }
  }, [waitingDomain, domain.reading]);

  const field = (input: Input) => {
    const port = input.type === InputType.PORT;
    const from = Number(value(input));
    return (
      <InputField
        key={input.name}
        input={input}
        value={value(input)}
        check={port ? portCheck(input) : undefined}
        warning={port ? lentWarning(input) : undefined}
        free={port ? ports.free(validPortNumber(value(input)) ? from : undefined, false, othersOf(input)) : undefined}
        autoFocus={changing.has(input.name)}
        onChange={(next) => setTyped((was) => ({ ...was, [input.name]: next }))}
      />
    );
  };

  // A default as its line, or its field once someone changes it.
  const line = (input: Input) =>
    open(input) ? (
      field(input)
    ) : (
      <Chosen
        key={input.name}
        label={input.label}
        value={value(input)}
        state={input.type === InputType.PORT ? <PortState check={portCheck(input)} /> : undefined}
        onChange={() => change(input.name)}
      />
    );

  if (addingFor) {
    const need = addingFor;
    return (
      <ConnectionSheet
        onClose={() => setAddingFor(undefined)}
        onSaved={(name) => {
          setAddingFor(undefined);
          setAdded((was) => ({ ...was, [need]: name }));
          setNeedPicks((was) => ({ ...was, [need]: `connection:${name}` }));
          void connections.refetch();
          void got.refetch();
        }}
        existing={connections.data?.connections ?? []}
        forInstall={app}
        kind={needs.some((n) => n.name === need && isMail(n)) ? "mail" : "storage"}
      />
    );
  }

  return (
    <Sheet
      open
      over={plan ? <PlanView opening={plan} /> : undefined}
      title={engines ? t`New database` : t`Install ${app}`}
      subtitle={engines ? undefined : entryWords.summary}
      onClose={onClose}
      className={cx(
        "app-sheet",
        "catalog-sheet",
        phone && "is-phone",
        hand.inPlace && "is-in-place",
        hand.handing && "is-handing-on",
      )}
      footer={
        <>
          <span className="dw-sheet-note">
            <Icon name={entry?.hostAccess ? "shield" : "commit"} size={14} />
            {unmet && unmetShares ? (
              <Trans>Choose its {unmetWord} to review the plan</Trans>
            ) : unmet ? (
              <Trans>Nothing here can make its {unmetWord} yet</Trans>
            ) : missing || ownEmpty ? (
              <Trans>Give {missingLabel} a value to review the plan</Trans>
            ) : ownWrong ? (
              <Trans>Fix {wrongLabel} to review the plan</Trans>
            ) : limitsInvalid ? (
              <Trans>Fix the limits of {badService} to review the plan</Trans>
            ) : entry?.hostAccess ? (
              <Trans>You approve what it reaches in the plan</Trans>
            ) : (
              <Trans>Nothing runs until you apply the plan</Trans>
            )}
          </span>
          {onBack ? (
            <Button
              variant="ghost"
              size={phone ? "lg" : "md"}
              icon="arrow-left"
              onClick={() => {
                hand.handOn();
                onBack();
              }}
            >
              <Trans>Back</Trans>
            </Button>
          ) : (
            // In New app, Back takes Cancel's place, and the sheet's close button still leaves.
            <Button variant="ghost" size={phone ? "lg" : "md"} onClick={onClose}>
              <Trans>Cancel</Trans>
            </Button>
          )}
          <Button
            variant="primary"
            size={phone ? "lg" : "md"}
            loading={busy || waitingDomain}
            disabled={!ready}
            kbd={phone ? undefined : onApple() ? "⌘↵" : "Ctrl ↵"}
            onClick={() => void submit()}
            {...mayInstall.off}
          >
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <form
        className="app-form"
        onSubmit={(event) => void submit(event)}
        onKeyDown={(event) => {
          if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) void submit(event);
        }}
      >
        {/* Lets Enter in a field do what the button in the sheet's footer does. */}
        <button type="submit" hidden />
        {got.error ? (
          <Callout tone="critical" title={t`Couldn't read this app`}>
            {sentence(got.error)}
          </Callout>
        ) : null}
        {origins.error ? (
          <Callout tone="critical" title={t`Couldn't read the sources`}>
            {sentence(origins.error)}{" "}
            <Button variant="ghost" onClick={() => void origins.refetch()}>
              <Trans>Try again</Trans>
            </Button>
          </Callout>
        ) : null}
        {failure ? (
          <Callout tone="critical" title={t`Can't make a plan`}>
            {failure}
          </Callout>
        ) : null}
        {entry && (origins.data || origins.error) ? (
          <>
            {domain.section}
            <div className="catalog-chosen-list">
              {engines ? (
                <EnginePicker groups={engines.groups} value={id} onPick={engines.onPick} disabled={busy} />
              ) : (
                <Chosen label={t`Version`} value={entry.version} />
              )}
              {nameOpen ? (
                <NameField
                  value={typedName ?? got.data?.project ?? ""}
                  name={name}
                  state={nameState}
                  next={nameNext}
                  autoFocus={changing.has("name") && !nameError}
                  error={
                    nameError ??
                    (nameInvalid
                      ? t`Use lowercase letters, digits and dashes, starting with a letter, such as shop.`
                      : undefined)
                  }
                  onChange={(next) => {
                    setTypedName(next);
                    setNameError(undefined);
                  }}
                />
              ) : (
                <Chosen label={t`Name`} value={name} onChange={() => change("name")} />
              )}
              {fleet ? (
                <RunsOnField
                  value={chosenServers}
                  onChange={(next) => {
                    setChosenServers(next);
                    setServersError(undefined);
                  }}
                  servers={servers ?? []}
                  unfit={(server) => unfitWords(unfitOn(runsOn, server))}
                  hint={noneFit ? undefined : runsOnHint}
                  error={
                    serversError ??
                    (noneFit ? t`Runs on ${archList} alone, and none of your servers is ${archList}.` : undefined)
                  }
                  action={
                    noneFit && mayAddServer.allowed ? (
                      <Button size="sm" variant="secondary" icon="plus" onClick={() => setAddingServer(true)}>
                        <Trans>Add server</Trans>
                      </Button>
                    ) : undefined
                  }
                />
              ) : only ? (
                <Chosen
                  label={t`Runs on`}
                  value={only.name}
                  tone={onlyUnfit === undefined ? undefined : "warning"}
                  state={
                    onlyUnfit === undefined ? undefined : (
                      <>
                        <span className="dw-field-error" role="alert">
                          {onlyUnfit === "unknown"
                            ? t`${onlyName} hasn't said its architecture yet, so it can't take this app. It does once its agent connects.`
                            : t`This app runs on ${archList} alone, and ${onlyName} is ${onlyUnfit}.`}
                        </span>
                        {onlyUnfit !== "unknown" && mayAddServer.allowed ? (
                          <Button size="sm" variant="secondary" icon="plus" onClick={() => setAddingServer(true)}>
                            <Trans>Add server</Trans>
                          </Button>
                        ) : null}
                      </>
                    )
                  }
                />
              ) : null}
              {top.map(line)}
              {needs.map((need) => {
                const options = needOptions.get(need.name) ?? [];
                const pick = pickOf(need.name);
                if (isConnected(need)) {
                  return (
                    <StorageNeed
                      key={need.name}
                      need={need}
                      app={app}
                      options={options}
                      value={pick?.choice ?? ""}
                      picking={changing.has(`need:${need.name}`)}
                      disabled={busy}
                      onChange={() => change(`need:${need.name}`)}
                      onPick={(choice) => setNeedPicks((was) => ({ ...was, [need.name]: choice }))}
                      onAdd={() => setAddingFor(need.name)}
                      onShare={shareConnection}
                    />
                  );
                }
                const catalogEntries = pick ? [] : entriesFor(need, (id) => catalogIds.has(id));
                if ((changing.has(`need:${need.name}`) || !pick) && options.length > 0) {
                  return (
                    <NeedPicker
                      key={need.name}
                      need={need}
                      app={app}
                      options={options}
                      value={pick?.choice ?? ""}
                      disabled={busy}
                      ownEngineEntry={ownEngineEntry}
                      hasOwnCatalog={hasOwnCatalog}
                      catalogEntries={catalogEntries}
                      serverFor={(nameOrId) =>
                        servers?.find((server) => server.id === nameOrId || server.name === nameOrId)
                      }
                      on={serverIds}
                      onRunOn={fleet ? (id) => setChosenServers([id]) : undefined}
                      onPick={(choice) => setNeedPicks((was) => ({ ...was, [need.name]: choice }))}
                      onUpgrade={upgradeFor}
                    />
                  );
                }
                if (!pick) {
                  return (
                    <Chosen
                      key={need.name}
                      label={need.label}
                      value={t`Nothing here can make one yet`}
                      tone="warning"
                      state={<NeedCatalogLinks entries={catalogEntries} />}
                    />
                  );
                }
                const engine = engineName(pick.engine);
                const version = pick.version;
                const service = pick.service;
                const project = pick.project;
                return (
                  <Chosen
                    key={need.name}
                    label={need.label}
                    value={
                      service
                        ? t`Shares ${service} in ${project}`
                        : version
                          ? t`New ${engine} ${version} beside ${app}`
                          : t`New ${engine} beside ${app}`
                    }
                    plain
                    onChange={options.length > 1 ? () => change(`need:${need.name}`) : undefined}
                  />
                );
              })}
              {source ? (
                <Chosen label={t`Catalog`} value={t`${named(source)} · Not tested by Dockwell`} tone="warning" />
              ) : null}
              {entry.hostAccess ? <Chosen label={t`Reaches`} value={entry.hostAccess} tone="warning" /> : null}
            </div>
            {companions.length > 0 ? (
              <section className="catalog-companions" aria-label={t({ message: "Tools", context: "companions" })}>
                {companions.map((c) => (
                  <div key={c.service} className={cx("catalog-companion", isOn(c) && "is-on")}>
                    <Switch
                      label={c.label}
                      description={c.purpose}
                      checked={isOn(c)}
                      disabled={busy}
                      onChange={(on) => setTurned((was) => ({ ...was, [c.service]: on }))}
                    />
                    {isOn(c) ? (
                      <div className="catalog-companion-more">
                        <div className="catalog-chosen-list">
                          {inputs.filter((input) => c.inputs.includes(input.name)).map(line)}
                        </div>
                        <Facts
                          facts={c.notes.map((note, i) => ({ key: `${c.service}-${i}`, icon: "question", text: note }))}
                          className="catalog-sheet-facts"
                        />
                      </div>
                    ) : null}
                  </div>
                ))}
              </section>
            ) : null}
            <Facts facts={facts} className="catalog-sheet-facts" />
            <Advanced open={advancedOpen} onOpenChange={setAdvancedOpen} summary={summary}>
              {more.map(field)}
              {spreadNeeds.map((need) => (
                <SelectField
                  key={`runs-${need.name}`}
                  label={t`Where ${inSentence(need.label)} runs`}
                  hint={t`${app} on its other servers reaches it by its private name.`}
                  value={needServersAsked[need.name] ?? ""}
                  disabled={busy}
                  onChange={(event) => setNeedServers((was) => ({ ...was, [need.name]: event.target.value }))}
                  options={[
                    { value: "", label: t`The server with the most free memory` },
                    ...chosenServers.map((id) => ({
                      value: id,
                      label: servers?.find((server) => server.id === id)?.name ?? id,
                    })),
                  ]}
                />
              ))}
              {generated.length > 0 ? (
                <div className="catalog-chosen-list">
                  {generated.map((input) =>
                    own[input.name] !== undefined ? (
                      <OwnSecretField
                        key={input.name}
                        input={input}
                        value={own[input.name] ?? ""}
                        onChange={(next) => setOwn((was) => ({ ...was, [input.name]: next }))}
                        onUseGenerated={() =>
                          setOwn((was) => Object.fromEntries(Object.entries(was).filter(([k]) => k !== input.name)))
                        }
                      />
                    ) : (
                      <Chosen
                        key={input.name}
                        label={input.label}
                        value={input.logged ? t`Generated, in ${app}'s log` : t`Generated and sealed`}
                        plain
                        changeLabel={t`Set my own`}
                        changeName={t`Set my own ${inSentence(input.label)}`}
                        onChange={() => setOwn((was) => ({ ...was, [input.name]: "" }))}
                      />
                    ),
                  )}
                </div>
              ) : null}
              <Limits
                parts={parts}
                changing={changing}
                cpusOf={cpusOf}
                memoryOf={memoryOf}
                restartOf={restartOf}
                errorsOf={limitErrors}
                onChangeLine={(part) => change(`limits:${part.service}`)}
                onChange={setLimit}
              />
              <Parts
                parts={parts}
                typed={(name) => {
                  const input = inputs.find((i) => i.name === name);
                  return input ? value(input).trim() : "";
                }}
              />
              <p className="catalog-sheet-source">
                <Trans>
                  {app} is under the {license} licence.
                </Trans>{" "}
                {projectLink(entry.homepage) ? (
                  <a href={projectLink(entry.homepage)} target="_blank" rel="noreferrer" className="catalog-link">
                    <Trans>Its site</Trans>
                  </a>
                ) : null}
              </p>
              {command ? <CopyAsCommand command={command} /> : null}
            </Advanced>
          </>
        ) : !got.error ? (
          <Loading label={entry ? t`Reading the sources` : t`Reading this app`} className="catalog-chosen-list">
            <Skeleton shape="block" height={72} />
            {[64, 48, 56].map((width) => (
              <SkeletonField key={width} label={width} />
            ))}
          </Loading>
        ) : null}
      </form>
      {addingServer ? (
        <AddServerSheet
          control={controlServer ? { id: controlServer.id, name: controlServer.name } : undefined}
          started={join.started}
          onClose={() => setAddingServer(false)}
          overForm
        />
      ) : null}
    </Sheet>
  );
}

/**
 * A default as a line: what it is, its value, a state when it has one (a port's
 * Free), and Change, which turns it into its field.
 */
function Chosen({
  label,
  value,
  state,
  onChange,
  tone,
  plain,
  changeLabel,
  changeName,
}: {
  label: string;
  value: string;
  state?: ReactNode;
  onChange?: () => void;
  tone?: "warning";
  /** The value is words, not something to copy, such as "Generated and sealed". */
  plain?: boolean;
  /** What the action says in place of Change, such as "Set my own", and its name for a screen reader. */
  changeLabel?: string;
  changeName?: string;
}) {
  const { t } = useLingui();
  const id = useId();
  const what = inSentence(label);
  return (
    <fieldset className={cx("catalog-chosen", tone && `is-${tone}`)} aria-labelledby={id}>
      <span id={id} className="catalog-chosen-label">
        {label}
      </span>
      <span className="catalog-chosen-value">
        {tone === "warning" ? <Icon name="shield" size={14} className="catalog-chosen-icon" /> : null}
        {plain || tone ? <span>{value}</span> : <code>{value}</code>}
        {state}
        {onChange ? (
          <button
            type="button"
            className="catalog-change"
            aria-label={changeName ?? t`Change ${what}`}
            onClick={onChange}
          >
            {changeLabel ?? <Trans>Change</Trans>}
          </button>
        ) : null}
      </span>
    </fieldset>
  );
}

/**
 * What each part may use of the server and when Docker restarts it, as its entry
 * gives them: a line for each, and Change for its fields. An upgrade keeps what's
 * set here, as it keeps what someone changes on the app.
 */
function Limits({
  parts,
  changing,
  cpusOf,
  memoryOf,
  restartOf,
  errorsOf,
  onChangeLine,
  onChange,
}: {
  parts: readonly CatalogPart[];
  changing: ReadonlySet<string>;
  cpusOf: (part: CatalogPart) => string;
  memoryOf: (part: CatalogPart) => string;
  restartOf: (part: CatalogPart) => RestartPolicy;
  errorsOf: (part: CatalogPart) => { cpus?: string; memory?: string };
  onChangeLine: (part: CatalogPart) => void;
  onChange: (part: CatalogPart, next: Limit) => void;
}) {
  const { t } = useLingui();
  const words = useAppWords();
  const titleId = useId();
  if (parts.length === 0) return null;
  // A field left empty keeps what the entry gives.
  const line = (part: CatalogPart) => {
    const cpus = cpusOf(part).trim() || part.cpus;
    const memory = memoryOf(part).trim() || part.memory;
    const uses = [cpus ? t`${cpus} vCPU` : "", memory].filter(Boolean).join(", ");
    return `${uses || t`No limits`} · ${t`Restarts ${inSentence(words.restart(restartOf(part)))}`}`;
  };
  return (
    <section className="catalog-limits" aria-labelledby={titleId}>
      <h3 id={titleId}>
        <Trans>Limits and restarts</Trans>
      </h3>
      <div className="catalog-chosen-list">
        {parts.map((part) => {
          if (!changing.has(`limits:${part.service}`)) {
            return (
              <Chosen
                key={part.service}
                label={part.service}
                value={line(part)}
                plain
                onChange={() => onChangeLine(part)}
              />
            );
          }
          const errors = errorsOf(part);
          return (
            <fieldset key={part.service} className="catalog-limit" aria-label={part.service}>
              <legend className="catalog-chosen-label">{part.service}</legend>
              <div className="app-settings-grid">
                <TextField
                  label={t`CPU limit`}
                  mono
                  inputMode="decimal"
                  autoFocus
                  value={cpusOf(part)}
                  placeholder={part.cpus ? t`Entry's: ${part.cpus}` : t`No limit`}
                  suffix="vCPU"
                  error={errors.cpus}
                  onChange={(event) => onChange(part, { cpus: event.target.value })}
                />
                <TextField
                  label={t`Memory limit`}
                  mono
                  value={memoryOf(part)}
                  placeholder={part.memory ? t`Entry's: ${part.memory}` : t`No limit`}
                  hint={t`Such as 512M or 2G.`}
                  error={errors.memory}
                  onChange={(event) => onChange(part, { memory: event.target.value })}
                />
                <SelectField
                  label={t`Restarts`}
                  value={String(restartOf(part))}
                  onChange={(event) => onChange(part, { restart: Number(event.target.value) as RestartPolicy })}
                  options={RESTARTS.map((p) => ({ value: String(p), label: words.restart(p) }))}
                />
              </div>
            </fieldset>
          );
        })}
      </div>
    </section>
  );
}

/**
 * The engine of a new database, one choice for each engine the catalog makes, and
 * then its version, where catalogs bring more than one, each with the catalog it
 * comes from, the default first: Dockwell's own, then the newest stable.
 */
function EnginePicker({
  groups,
  value,
  onPick,
  disabled,
}: {
  groups: readonly EngineGroup[];
  value: string;
  onPick: (id: string) => void;
  // While its plan is asked for, the pick stays as it is.
  disabled?: boolean;
}) {
  const { t } = useLingui();
  const id = useId();
  const versionsId = useId();
  const { origins } = useOrigins();
  const sourceNames = useSourceNames();
  const picked = groupOf(groups, value);
  const entry = picked?.entries.find((e) => e.id === value);
  return (
    <>
      <fieldset className="catalog-engines is-all" aria-labelledby={id} disabled={disabled}>
        <span id={id} className="catalog-chosen-label">
          {t`Engine`}
        </span>
        <span className="catalog-engines-list">
          {groups.map((group) => {
            const first = group.entries[0];
            if (!first) return null;
            return (
              <label key={group.engine} className={cx("catalog-engine", group === picked && "is-picked")}>
                <input
                  type="radio"
                  name={id}
                  value={first.id}
                  checked={group === picked}
                  onChange={() => onPick(first.id)}
                />
                <span className="catalog-engine-name">{group.name}</span>
              </label>
            );
          })}
        </span>
      </fieldset>
      {picked && picked.entries.length > 1 ? (
        <fieldset className="catalog-engines" aria-labelledby={versionsId} disabled={disabled}>
          <span id={versionsId} className="catalog-chosen-label">
            {t`Version`}
          </span>
          <span className="catalog-engines-list">
            {picked.entries.map((e) => (
              <label key={e.id} className={cx("catalog-engine", e.id === value && "is-picked")}>
                <input
                  type="radio"
                  name={versionsId}
                  value={e.id}
                  checked={e.id === value}
                  onChange={() => onPick(e.id)}
                />
                <code className="catalog-engine-name">{e.version}</code>
                <span className="catalog-engine-from">{sourceNames(origins.get(e.id)?.name ?? "")}</span>
              </label>
            ))}
          </span>
        </fieldset>
      ) : entry ? (
        <Chosen label={t`Version`} value={entry.version} />
      ) : null}
    </>
  );
}

/** The catalog entries that may provide the engine a need takes. */
function NeedCatalogLinks({ entries }: { entries: ReturnType<typeof entriesFor> }) {
  if (entries.length === 0) return null;
  return (
    <span className="catalog-need-where">
      {entries.map(({ id, engine }) => {
        const name = engineName(engine);
        return (
          <Link key={id} to="/catalog/$entryId" params={{ entryId: id }} className="catalog-link">
            <Trans>{name} in the catalog</Trans>
          </Link>
        );
      })}
    </span>
  );
}

/**
 * How a need is met, picked from what can make a new one beside the app, each with
 * the version it installs, and what the app takes beneath them.
 */
function NeedPicker({
  need,
  app,
  options,
  value,
  onPick,
  onUpgrade,
  ownEngineEntry,
  hasOwnCatalog,
  catalogEntries,
  serverFor,
  on = [],
  onRunOn,
  disabled,
}: {
  need: Need;
  app: string;
  options: readonly CatalogNeedOption[];
  // The servers the app is set to run on, by ID, whose reach to a database on
  // another server each option says (ADR 0134), and how to set it to one.
  on?: readonly string[];
  onRunOn?: (serverId: string) => void;
  value: string;
  onPick: (choice: string) => void;
  // Plans the upgrade of the install a server is part of, which lets it be shared.
  onUpgrade: (option: CatalogNeedOption) => void;
  ownEngineEntry: (engine: Engine) => { id: string; catalog?: string } | undefined;
  hasOwnCatalog: boolean;
  catalogEntries: ReturnType<typeof entriesFor>;
  serverFor: (nameOrId: string) => ServerSummary | undefined;
  // While its plan is asked for, the pick stays as it is.
  disabled?: boolean;
}) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const changeSheet = useChangeSheet();
  const may = useMay();
  const agentBehind = useAgentBehind();
  const serverState = useServerState();
  const mayUpgrade = useMayUpgradeAgents();
  const mayReadUpdates = useMay()(UpdateService.method.getServerUpdates).allowed;
  const id = useId();
  const fresh = options.filter((o) => o.service === "");
  // A database on another server than the app's is reached over the private network:
  // its row for each server the app runs on says how, or why it can't (ADR 0134).
  const [onlyBeside, setOnlyBeside] = useState("");
  const dbServerOf = (o: CatalogNeedOption) => o.reach[0]?.toServerId || serverFor(o.servers[0] ?? "")?.id || "";
  const apart = (o: CatalogNeedOption) => dbServerOf(o) !== "" && on.some((id) => id !== dbServerOf(o));
  const rowsFor = (o: CatalogNeedOption) => o.reach.filter((r) => on.includes(r.fromServerId));
  const acrossBlock = (o: CatalogNeedOption) => {
    if (o.why !== "" || !apart(o)) return undefined;
    const rows = rowsFor(o);
    if (rows.length === 0) return { block: CatalogDatabaseBlock.OTHER_SERVER } as CatalogNeedReach;
    return rows.find((r) => r.block !== CatalogDatabaseBlock.UNSPECIFIED);
  };
  const rankOf = (o: CatalogNeedOption) => {
    if (o.why !== "" || acrossBlock(o)) return Number.MAX_SAFE_INTEGER;
    if (!apart(o)) return -1;
    return Math.max(0, ...rowsFor(o).map((r) => r.rttMicros || 1e9));
  };
  const yours = options
    .filter((o) => o.service !== "")
    .filter((o) => onlyBeside === "" || dbServerOf(o) === onlyBeside)
    .map((o, i) => ({ o, i }))
    .sort((a, b) => rankOf(a.o) - rankOf(b.o) || a.i - b.i)
    .map(({ o }) => o);
  const shareableOwnEngines = new Set(yours.filter((o) => o.ownCatalogDatabase && !o.why).map((o) => o.engine));
  const installTargets = new Map<Engine, { id: string; catalog?: string }>();
  for (const option of yours) {
    if (!option.blockingCatalog || shareableOwnEngines.has(option.engine) || installTargets.has(option.engine))
      continue;
    const target = ownEngineEntry(option.engine);
    if (target) installTargets.set(option.engine, target);
  }
  const or = t`or`;
  const ms = (micros: number) =>
    micros < 10_000 ? i18n.number(micros / 1000, { maximumFractionDigits: 1 }) : i18n.number(Math.round(micros / 1000));
  // How the app's servers reach a database on another: "On vps-2 · 0.8 ms".
  const reachLine = (o: CatalogNeedOption) => {
    const rows = rowsFor(o);
    const to = (
      <RefLink kind="server" id={dbServerOf(o)} look="plain">
        {rows[0]?.toServer ?? o.servers[0]}
      </RefLink>
    );
    const measured = rows.filter((r) => r.rttMicros > 0).map((r) => r.rttMicros);
    if (measured.length === 0) return <Trans>On {to} · round trip not measured yet</Trans>;
    const low = ms(Math.min(...measured));
    const high = ms(Math.max(...measured));
    if (rows.length === 1)
      return (
        <Trans>
          On {to} · {low} ms
        </Trans>
      );
    const count = rows.length;
    return (
      <Trans>
        On {to} · {low} to {high} ms from {count} servers
      </Trans>
    );
  };
  // Why the app's server can't reach a database on another, in its own words.
  const blockedAcross = (o: CatalogNeedOption, r: CatalogNeedReach) => {
    const { service } = o;
    const from = r.fromServer;
    const to = r.toServer || o.servers[0] || "";
    switch (r.block) {
      case CatalogDatabaseBlock.LINK_ENDPOINT:
        return t`Set a host, address or URL with a managed host before connecting across servers`;
      case CatalogDatabaseBlock.MONGODB_TOPOLOGY:
        return t`Choose a standalone MongoDB or a MongoDB router for a link across servers`;
      case CatalogDatabaseBlock.MONGODB_SRV:
        return t`Use a mongodb:// URL with a host and port, or choose a database beside the app`;
      case CatalogDatabaseBlock.CACHE_TOPOLOGY:
        return t`A cross-server cache link needs a standalone instance with a known port`;
      case CatalogDatabaseBlock.CACHE_KEY_PREFIX:
        return t`This app doesn't set a key prefix. Run it beside the cache or choose another cache.`;
      case CatalogDatabaseBlock.CACHE_AGENT_UPDATE_REQUIRED:
        return t`The agent on ${to} can't end cache sessions after a password change`;
      case CatalogDatabaseBlock.REDIS_CHANNELS_UNSUPPORTED:
        return t`Choose a cache with a confirmed Redis version of 6.2 or later`;
      case CatalogDatabaseBlock.OTHER_SERVER:
        return t`Runs on another server`;
      case CatalogDatabaseBlock.NO_PRIVATE_NETWORK:
        return t`${from} and ${to} aren't on a private network, so ${app} can't reach ${service}`;
      case CatalogDatabaseBlock.NO_PRIVATE_PATH:
        return t`${from} has no working path to ${to}, so ${app} can't reach ${service}`;
      case CatalogDatabaseBlock.NETWORK_PREDATES_MESH:
        return t`${service} was deployed before the private network, so other servers can't reach it`;
      case CatalogDatabaseBlock.OWN_NETWORKS:
        return t`${service} runs on networks of its own, so its address can't be kept`;
      case CatalogDatabaseBlock.APP_OWN_NETWORKS:
        return t`${app} runs on a network of its own, which the private network doesn't carry`;
      case CatalogDatabaseBlock.APP_HOST_NETWORK:
        return t`${app} runs on the server's own network, so it can't use a private network path`;
      case CatalogDatabaseBlock.MOVING:
        return t`${service} is moving to another server`;
      case CatalogDatabaseBlock.NOT_SERVING:
        return t`${service} isn't running, so its name has no address`;
      case CatalogDatabaseBlock.AGENT_UPDATE_REQUIRED: {
        const target = r.blockingServerId && r.blockingServerId === r.toServerId ? to : from;
        return t`The agent on ${target} can't keep this link's path`;
      }
      case CatalogDatabaseBlock.SERVER_NOT_CONNECTED:
        return t`Its server isn't connected`;
      default:
        return i18n.locale === "en" && r.why ? r.why : t`This database can't be shared`;
    }
  };
  const blocked = (option: CatalogNeedOption) => {
    const { blockingApp, blockingRelease, engine, version } = option;
    const name = engineName(engine);
    switch (option.databaseBlock) {
      case CatalogDatabaseBlock.USERS_UNSUPPORTED:
        return t`Dockwell can't make an app its own user on ${name} yet`;
      case CatalogDatabaseBlock.REDIS_SINGLE_PASSWORD:
        return t`Redis ${version} keeps one password. Upgrade to Redis 6.2 or later so each app can have its own user.`;
      case CatalogDatabaseBlock.REDIS_CHANNELS_UNSUPPORTED:
        return t`Redis ${version} can't limit apps to their own channels. Upgrade to Redis 6.2 or later.`;
      case CatalogDatabaseBlock.NO_PASSWORD:
        return t`Asks no one for a password, so every app on it is its administrator`;
      case CatalogDatabaseBlock.NO_ACCESS_CONTROL:
        return engine === Engine.CLICKHOUSE
          ? t`Dockwell hasn't verified that this ClickHouse requires an administrator password`
          : t`Runs without access control, so every app on it reaches every other's data`;
      case CatalogDatabaseBlock.APP_SENDS_NO_USER:
        return t`${app} sends a password alone, so it would sign in as the server's administrator`;
      case CatalogDatabaseBlock.INCOMPATIBLE_VERSION: {
        const accepted = takesLine(need, engine);
        return t`${app} takes ${accepted}`;
      }
      case CatalogDatabaseBlock.EXTERNAL_ADMINISTRATOR:
        return t`${blockingApp} signs in to it as its administrator`;
      case CatalogDatabaseBlock.OWNED_BY_INSTALL:
        return blockingRelease
          ? t`${blockingApp}'s release ${blockingRelease} keeps it in its own install`
          : t`Part of ${blockingApp}'s install, whose upgrades would change it`;
      case CatalogDatabaseBlock.UPGRADE_ARCHITECTURE: {
        if (option.upgradeArchitectures.length > 0) {
          const architectures = option.upgradeArchitectures.join(` ${or} `);
          return t`Part of ${blockingApp}'s install. Its upgrade runs only on ${architectures}`;
        }
        return t`Part of ${blockingApp}'s install. Its upgrade can't run on the servers it uses`;
      }
      case CatalogDatabaseBlock.MULTIPLE_SERVERS:
        return t`Runs on more than one server`;
      case CatalogDatabaseBlock.LINK_ENDPOINT:
        return t`Set a host, address or URL with a managed host before connecting across servers`;
      case CatalogDatabaseBlock.MONGODB_TOPOLOGY:
        return t`Choose a standalone MongoDB or a MongoDB router for a link across servers`;
      case CatalogDatabaseBlock.MONGODB_SRV:
        return t`Use a mongodb:// URL with a host and port, or choose a database beside the app`;
      case CatalogDatabaseBlock.OTHER_SERVER:
        return t`Runs on another server`;
      case CatalogDatabaseBlock.AGENT_UPDATE_REQUIRED:
        return t`Its server's agent is out of date`;
      case CatalogDatabaseBlock.SERVER_NOT_CONNECTED:
        return t`Its server isn't connected`;
      case CatalogDatabaseBlock.OTHER_PROJECT_ROLES_REQUIRED:
        return t`Its apps keep to their own keys, and this one keeps no prefix: sharing it takes a role in each of their projects`;
      default:
        return i18n.locale === "en" ? option.why : t`This database can't be shared`;
    }
  };
  // Sharing without a prefix a server whose apps keep apart ends that, for apps in
  // the projects named, which choosing it takes a role in.
  const endsApart = (apps: string) =>
    t`Its apps keep to their own keys, and this one keeps no prefix: ${apps} and it could read and change each other's data`;
  // A shared server's state: who shares it, and how its apps keep apart, or don't.
  const sharedState = (how: ReturnType<typeof keepsApart>, apps: string) => {
    switch (how) {
      case "prefixes":
        return apps
          ? t`Shared with ${apps} · each app has a user of its own, and keeps to its own keys`
          : t`Each app has a user of its own, and keeps to its own keys`;
      case "no":
        return apps
          ? t`Shared with ${apps} · its apps can read and change each other's data`
          : t`Its apps can read and change each other's data`;
      default:
        return apps ? t`Shared with ${apps} · each app has a user of its own` : t`Each app has a user of its own`;
    }
  };
  return (
    <fieldset className="catalog-engines catalog-need" aria-labelledby={id} disabled={disabled}>
      <span id={id} className="catalog-chosen-label">
        {need.label}
      </span>
      <div className="catalog-need-ways">
        {value === "" && options.every((o) => o.why !== "") ? (
          <div className="catalog-need-unavailable">
            <Icon name="shield" size={14} className="catalog-chosen-icon" />
            <Trans>Nothing here can make one yet</Trans>
            <NeedCatalogLinks entries={catalogEntries.filter(({ engine }) => !installTargets.has(engine))} />
          </div>
        ) : null}
        {fresh.length > 0 ? (
          <span className="catalog-engines-list">
            {fresh.map((option) => {
              const name = engineName(option.engine);
              return (
                <label key={option.choice} className={cx("catalog-engine", option.choice === value && "is-picked")}>
                  <input
                    type="radio"
                    name={id}
                    value={option.choice}
                    checked={option.choice === value}
                    onChange={() => onPick(option.choice)}
                  />
                  <span className="catalog-engine-name">
                    <Trans>New {name}</Trans>
                  </span>
                  {option.version ? (
                    <>
                      {" "}
                      <code className="catalog-engine-version">{option.version}</code>
                    </>
                  ) : null}
                </label>
              );
            })}
          </span>
        ) : null}
        <span className="catalog-need-takes">{takesLine(need)}</span>
        {yours.length > 0 || onlyBeside !== "" ? (
          <div className="catalog-need-yours">
            <span className="catalog-need-yours-title">
              <Trans>Use one you have</Trans>
            </span>
            {onlyBeside ? (
              <Button className="catalog-need-action" size="sm" variant="ghost" onClick={() => setOnlyBeside("")}>
                <Trans>Show databases on every server</Trans>
              </Button>
            ) : null}
            {yours.map((option) => {
              const { service, project, blockingCatalog: source, upgradeInstall, upgradeApp: upgraded } = option;
              const engine = engineName(option.engine);
              const across = acrossBlock(option);
              const off = option.why !== "" || across !== undefined;
              const far = !off && apart(option) ? rowsFor(option).find((r) => r.far) : undefined;
              const farMs = far ? ms(far.rttMicros) : "";
              const selected = option.choice === value;
              const chooseOwn = source && shareableOwnEngines.has(option.engine);
              const target = source ? installTargets.get(option.engine) : undefined;
              const serverName = option.servers[0];
              const blocker = across?.block ?? option.databaseBlock;
              const agentBlocked =
                blocker === CatalogDatabaseBlock.AGENT_UPDATE_REQUIRED ||
                blocker === CatalogDatabaseBlock.CACHE_AGENT_UPDATE_REQUIRED;
              const disconnected = blocker === CatalogDatabaseBlock.SERVER_NOT_CONNECTED;
              const fixServer =
                across?.blockingServerId ||
                (across
                  ? blocker === CatalogDatabaseBlock.CACHE_AGENT_UPDATE_REQUIRED
                    ? across.toServerId
                    : [across.fromServerId, across.toServerId].find((sid) =>
                        disconnected ? serverFor(sid)?.connection !== Connection.CONNECTED : agentBehind(sid),
                      ) || across.fromServerId
                  : serverFor(serverName ?? "")?.id);
              const server = (agentBlocked || disconnected) && fixServer ? serverFor(fixServer) : undefined;
              const seen = server ? serverState(server) : undefined;
              const offline = seen && seen.kind !== "live" ? seen : undefined;
              const needsPassword =
                option.engine === Engine.CLICKHOUSE && option.databaseBlock === CatalogDatabaseBlock.NO_ACCESS_CONTROL;
              const cache = option.engine === Engine.REDIS || option.engine === Engine.VALKEY;
              const cacheBeside =
                across?.block === CatalogDatabaseBlock.CACHE_KEY_PREFIX ||
                across?.block === CatalogDatabaseBlock.CACHE_TOPOLOGY;
              const state = source ? (
                chooseOwn ? (
                  t`Upgrades from the catalog ${source} can change this database. Choose a database from Dockwell's own catalog.`
                ) : (
                  t`Upgrades from the catalog ${source} can change this database.`
                )
              ) : across ? (
                blockedAcross(option, across)
              ) : far ? (
                <span className="catalog-need-latency">
                  <Glyph shape={STATUS.degraded.shape} size={10} />
                  <span>
                    <Trans>
                      {service} is {farMs} ms from {far.fromServer}, so each query waits that long
                    </Trans>
                  </span>
                </span>
              ) : off ? (
                (offline?.title ?? blocked(option))
              ) : option.endsApart.length > 0 ? (
                endsApart(option.endsApart.join(", "))
              ) : apart(option) ? (
                <>
                  {reachLine(option)} · {sharedState(keepsApart(option), option.sharedWith.join(", "))}
                </>
              ) : (
                sharedState(keepsApart(option), option.sharedWith.join(", "))
              );
              return (
                <NeedOptionCard
                  key={option.choice}
                  group={id}
                  choice={option.choice}
                  selected={selected}
                  off={off}
                  name={
                    <Trans>
                      {service} in {project}
                    </Trans>
                  }
                  detail={
                    <>
                      {engine} {option.version}
                      {(cache || apart(option)) && option.databasePorts.length > 0 ? (
                        <>
                          {" · "}
                          <Trans>TCP {option.databasePorts.join(", ")}</Trans>
                        </>
                      ) : null}
                    </>
                  }
                  state={state}
                  stateHasLink={apart(option) && !off && !far && !source && option.endsApart.length === 0}
                  onPick={onPick}
                >
                  {far ? (
                    <>
                      {onRunOn ? (
                        <Button
                          className="catalog-need-action"
                          size="sm"
                          variant="secondary"
                          disabled={disabled}
                          onClick={() => onRunOn(far.toServerId)}
                        >
                          <Trans>Run on {far.toServer}</Trans>
                        </Button>
                      ) : null}
                      <Button
                        className="catalog-need-action"
                        size="sm"
                        variant="ghost"
                        disabled={disabled}
                        onClick={() => setOnlyBeside(far.fromServerId)}
                      >
                        <Trans>Use a database on {far.fromServer}</Trans>
                      </Button>
                    </>
                  ) : across &&
                    (across.block === CatalogDatabaseBlock.NO_PRIVATE_NETWORK ||
                      across.block === CatalogDatabaseBlock.NO_PRIVATE_PATH) ? (
                    <RouterButtonLink className="catalog-need-action" to="/servers" size="sm" disabled={disabled}>
                      {across.block === CatalogDatabaseBlock.NO_PRIVATE_NETWORK ? (
                        <Trans>Set up private network</Trans>
                      ) : (
                        <Trans>Open private network</Trans>
                      )}
                    </RouterButtonLink>
                  ) : across && cacheBeside && onRunOn ? (
                    <Button
                      className="catalog-need-action"
                      size="sm"
                      variant="secondary"
                      disabled={disabled}
                      onClick={() => onRunOn(across.toServerId)}
                    >
                      <Trans>Run on {across.toServer}</Trans>
                    </Button>
                  ) : (agentBlocked || disconnected) && fixServer ? (
                    offline?.fix ? (
                      <ServerStateFixButton
                        className="catalog-need-action"
                        state={offline}
                        size="sm"
                        disabled={disabled}
                      />
                    ) : disconnected ? (
                      <RouterButtonLink
                        className="catalog-need-action"
                        to="/servers/$serverId"
                        params={{ serverId: fixServer }}
                        size="sm"
                        disabled={disabled}
                      >
                        <Trans>Open the server</Trans>
                      </RouterButtonLink>
                    ) : mayUpgrade && agentBehind(fixServer) ? (
                      <UpgradeAgentLink className="catalog-need-action" serverIds={[fixServer]} disabled={disabled} />
                    ) : mayReadUpdates ? (
                      <RouterButtonLink
                        className="catalog-need-action"
                        to="/servers/$serverId/updates"
                        params={{ serverId: fixServer }}
                        size="sm"
                        disabled={disabled}
                      >
                        <Trans>Server updates</Trans>
                      </RouterButtonLink>
                    ) : null
                  ) : across && option.serviceId ? (
                    <RouterButtonLink
                      className="catalog-need-action"
                      to="/databases/$serviceId"
                      params={{ serviceId: option.serviceId }}
                      size="sm"
                      disabled={disabled}
                    >
                      <Trans>Open {service}</Trans>
                    </RouterButtonLink>
                  ) : needsPassword && option.serviceId ? (
                    <Button
                      className="catalog-need-action"
                      size="sm"
                      variant="secondary"
                      {...may(DatabaseService.method.changeDatabasePassword).off}
                      disabled={disabled || !may(DatabaseService.method.changeDatabasePassword).allowed}
                      onClick={() =>
                        changeSheet.open({
                          kind: "plan",
                          make: () =>
                            createClient(DatabaseService, transport).changeDatabasePassword({ id: option.serviceId }),
                        })
                      }
                    >
                      <Trans>Set a password</Trans>
                    </Button>
                  ) : upgradeInstall ? (
                    <Button
                      className="catalog-need-action"
                      size="sm"
                      variant="secondary"
                      disabled={disabled}
                      onClick={() => onUpgrade(option)}
                    >
                      <Trans>Upgrade {upgraded}</Trans>
                    </Button>
                  ) : target ? (
                    <RouterButtonLink
                      className="catalog-need-action"
                      to="/catalog/$entryId/install"
                      params={{ entryId: target.id }}
                      search={{ catalog: target.catalog }}
                      size="sm"
                      disabled={disabled}
                    >
                      <Trans>Install {engine}</Trans>
                    </RouterButtonLink>
                  ) : source && !chooseOwn ? (
                    <RouterButtonLink
                      className="catalog-need-action"
                      to="/catalog/sources"
                      hash={hasOwnCatalog ? undefined : "add-dockwell-catalog"}
                      size="sm"
                      disabled={disabled}
                    >
                      {hasOwnCatalog ? t`Check Dockwell's own catalog` : t`Add Dockwell's own catalog`}
                    </RouterButtonLink>
                  ) : null}
                </NeedOptionCard>
              );
            })}
          </div>
        ) : null}
      </div>
    </fieldset>
  );
}

/** Whether a port is free, as the port field says it beside the number. */
function PortState({ check }: { check: PortCheck }) {
  const words = useUIStrings().portField;
  if (check.state === "unknown") return null;
  return (
    <span className={cx("catalog-chosen-state", `is-${check.state}`)}>
      <Glyph
        shape={
          check.state === "checking"
            ? STATUS.deploying.shape
            : check.state === "free"
              ? TONE.healthy.shape
              : TONE.critical.shape
        }
        size={9}
      />
      {check.state === "taken" && check.by ? words.takenBy(check.by) : words[check.state]}
    </span>
  );
}

/**
 * What an install runs, as the plan will list it (Catalog-Install): the app you open
 * first, then what it keeps its data in, each with its image by tag, its volumes, and
 * what it reaches on the server, in red for what is as good as root and in amber for
 * the rest, as the plan marks them. A server path a person gives shows as they typed
 * it. The plan says the rest, such as the project and its secrets, so this counts nothing.
 */
function Parts({ parts, typed }: { parts: readonly CatalogPart[]; typed: (input: string) => string }) {
  const { t } = useLingui();
  if (parts.length === 0) return null;
  const reach = (part: CatalogPart, access: HostAccess, i: number): PlanChange => {
    const input = part.pathInputs[access.path];
    const path = (input ? typed(input) : "") || access.path;
    const shown = access.readOnly ? (
      <Trans>
        <code>{path}</code>, read-only
      </Trans>
    ) : (
      path
    );
    const words: Partial<Record<HostAccessKind, [string, PlanChange["to"]]>> = {
      [HostAccessKind.DOCKER_SOCKET]: [t`Docker's socket`, shown],
      [HostAccessKind.HOST_NETWORK]: [t`server's network`, <>{t`the server's own`}</>],
      [HostAccessKind.SERVER_PATH]: [t`server path`, shown],
      [HostAccessKind.EXTERNAL_NETWORK]: [t`server's network`, access.path],
      [HostAccessKind.CAPABILITY]: [t`capability`, access.path],
      [HostAccessKind.GROUP]: [t`group`, access.path],
    };
    const [label, to] = words[access.kind] ?? [t`reaches`, access.path];
    return { path: `host_access[${i}]`, label, to, tone: asGoodAsRoot(access) ? "critical" : "warning" };
  };
  const resources: PlanResource[] = parts.map((part) => ({
    id: part.service,
    action: "create",
    kind: part.database ? "database" : "app",
    kindLabel: part.database ? t`Database` : part.opens ? t`App you open` : t`App`,
    name: part.service,
    changes: [
      { path: "image", label: t`image`, to: part.image },
      ...part.volumes.map((volume, i) => ({ path: `volumes[${i}]`, label: t`volume`, to: volume })),
      ...part.hostAccess.map((access, i) => reach(part, access, i)),
    ],
  }));
  return (
    <section className="catalog-parts" aria-labelledby="catalog-parts-title">
      <div className="catalog-parts-head">
        <h3 id="catalog-parts-title">
          <Trans>What it installs</Trans>
        </h3>
        <span>
          <Trans>Each image pinned by digest</Trans>
        </span>
      </div>
      <PlanDiff resources={resources} noSummary />
    </section>
  );
}

/**
 * A field for one input, as its type asks: a port with whether it's free, and
 * a free one to take when it isn't. A secret never shows as you type it, or
 * stays in a browser's memory.
 */
function InputField({
  input,
  value,
  check,
  warning,
  free,
  autoFocus,
  onChange,
}: {
  input: Input;
  value: string;
  check: PortCheck | undefined;
  /** A line under a port that may not hold, in place of its help. */
  warning?: string | undefined;
  free: number | undefined;
  autoFocus: boolean;
  onChange: (next: string) => void;
}) {
  const { t } = useLingui();
  if (input.type === InputType.PORT) {
    return (
      <PortField
        label={
          // A port the entry publishes to everyone on purpose, which the plan asks you
          // to approve (ADR 0101). Every other port answers on the server alone.
          input.public ? (
            <>
              {input.label} <Tag words>{t`Public`}</Tag>
            </>
          ) : (
            input.label
          )
        }
        hint={warning ?? (input.hint || undefined)}
        autoFocus={autoFocus}
        value={value}
        check={check}
        suggestion={check?.state === "taken" ? free : undefined}
        onChange={onChange}
      />
    );
  }
  const secret = input.type === InputType.SECRET;
  return (
    <TextField
      label={input.label}
      hint={input.hint || undefined}
      optional={input.optional}
      mono={secret || input.type === InputType.TEXT}
      type={secret ? "password" : input.type === InputType.EMAIL ? "email" : "text"}
      autoComplete="off"
      autoFocus={autoFocus}
      value={value}
      onChange={(event) => onChange(event.target.value)}
    />
  );
}

/**
 * The name of what an install makes, checked as it's typed (Check as they go): free,
 * or taken with the next free one to use in a click and a way to what has it, so the
 * sheet never lands on a name the plan would refuse.
 */
function NameField({
  value,
  name,
  state,
  next,
  error,
  autoFocus,
  onChange,
}: {
  value: string;
  /** The name as it's checked: what's typed, without spaces at its ends. */
  name: string;
  state: NameState | undefined;
  next: string | undefined;
  error: string | undefined;
  autoFocus: boolean;
  onChange: (next: string) => void;
}) {
  const { t } = useLingui();
  const words = useUIStrings().portField;
  const stateId = useId();
  const page = useProjectPage(state === "taken" ? name : "");
  const use = next ? (
    <button type="button" className="catalog-inline-action" onClick={() => onChange(next)}>
      <Trans>Use {next}</Trans>
    </button>
  ) : null;
  const open = page ? (
    <Link {...page} className="catalog-inline-action">
      <Trans>Open {name}</Trans>
    </Link>
  ) : null;
  const message =
    error ??
    (state === "taken" ? (
      <>
        <Trans>A project named {name} is here already</Trans>
        {use ? <> · {use}</> : null}
        {open ? <> · {open}</> : null}
      </>
    ) : state === "before" ? (
      <>
        <Trans>A project named {name} was here before, and its data may come back</Trans>
        {use ? <> · {use}</> : null}
      </>
    ) : undefined);
  const shown = error ? undefined : state === "before" ? "taken" : state;
  return (
    <TextField
      label={t`Name`}
      mono
      autoFocus={autoFocus}
      value={value}
      error={message}
      aria-describedby={shown ? stateId : undefined}
      suffix={
        shown ? (
          <span id={stateId} className={cx("catalog-chosen-state", `is-${shown}`)} aria-live="polite">
            <Glyph
              shape={
                shown === "checking"
                  ? STATUS.deploying.shape
                  : shown === "free"
                    ? TONE.healthy.shape
                    : TONE.critical.shape
              }
              size={9}
            />
            <span>{words[shown]}</span>
          </span>
        ) : undefined
      }
      onChange={(event) => onChange(event.target.value)}
    />
  );
}

/**
 * A person's own value for a secret Dockwell would generate (Defaults first, power one
 * step away): hidden as it's typed or pasted, with Show, Copy, and Generate, which
 * fills a strong one here to keep; what the app takes says itself under the field and
 * turns to what's wrong as it's typed (Check as they go). It's sealed as a generated one
 * is, and never in a plan.
 *
 * On a phone the three sit under the field, with their words, so the field keeps its whole
 * width; a value shown that's still wider than the field reads whole under it.
 */
function OwnSecretField({
  input,
  value,
  onChange,
  onUseGenerated,
}: {
  input: Input;
  value: string;
  onChange: (next: string) => void;
  onUseGenerated: () => void;
}) {
  const { t } = useLingui();
  const [shown, setShown] = useState(false);
  const phone = useMediaQuery(PHONE_QUERY);
  const field = useRef<HTMLInputElement>(null);
  const [wider, setWider] = useState(false);
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const timer = setTimeout(() => setCopied(false), 2000);
    return () => clearTimeout(timer);
  }, [copied]);
  // Whether the value shown runs past the field's edge, as a 64-character one does on a phone.
  useLayoutEffect(() => {
    const el = field.current;
    if (!el || !shown || value === "") {
      setWider(false);
      return;
    }
    const measure = () => setWider(el.scrollWidth > el.clientWidth + 1);
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const watch = new ResizeObserver(measure);
    watch.observe(el);
    return () => watch.disconnect();
  }, [shown, value]);
  const rule = ownRule(input);
  const fault = value === "" ? undefined : ownFault(rule, value);
  const takes =
    rule.form === "hex"
      ? t`${rule.size} hex digits`
      : rule.form === "base64"
        ? t`${rule.size} bytes in base64`
        : rule.urlSafe
          ? t`At least ${rule.min} characters: letters, digits and - . _ ~`
          : t`At least ${rule.min} characters`;
  const faults: Record<OwnFault, string> = {
    ends: t`Take away the space at its start or end.`,
    form: rule.form === "base64" ? t`Use ${input.generate} bytes in base64.` : t`Use ${input.generate} hex digits.`,
    short: t`Use at least ${rule.form === "text" ? rule.min : 0} characters.`,
    unprintable: t`Use printable characters alone.`,
    url: t`Use letters, digits and - . _ ~ alone, as it goes in a URL.`,
  };
  const label = inSentence(input.label);
  const generate = () => {
    onChange(strongValue(rule, input.generate));
    setShown(true);
  };
  return (
    <div className="catalog-own">
      <TextField
        ref={field}
        label={input.label}
        mono
        autoFocus
        type={shown ? "text" : "password"}
        autoComplete="new-password"
        value={value}
        error={fault ? faults[fault] : undefined}
        hint={
          <span className={cx("catalog-own-takes", value !== "" && "is-met")}>
            {value !== "" ? <Glyph shape={TONE.healthy.shape} size={9} /> : null}
            {takes}
          </span>
        }
        onChange={(event) => onChange(event.target.value)}
        action={
          phone ? undefined : (
            <span className="catalog-own-actions">
              <button
                type="button"
                className="app-reveal"
                aria-pressed={shown}
                aria-label={t`Show ${label}`}
                title={shown ? t`Hide ${label}` : t`Show ${label}`}
                onClick={() => setShown((was) => !was)}
              >
                <Icon name="eye" size={16} />
              </button>
              {value !== "" ? (
                <CopyButton
                  variant="ghost"
                  iconOnly
                  text={value}
                  label={t`Copy ${label}`}
                  copiedLabel={t`${label} copied`}
                />
              ) : null}
              <Button variant="ghost" size="sm" onClick={generate}>
                <Trans>Generate</Trans>
              </Button>
            </span>
          )
        }
      />
      {wider ? (
        // The field holds it to edit; this reads it whole. Hidden from assistive technology, which reads the field.
        <code className="catalog-own-whole" aria-hidden="true">
          {value}
        </code>
      ) : null}
      {phone ? (
        // Short words a thumb can reach, each named in full for a screen reader.
        <div className="catalog-own-tools">
          <Button
            variant="secondary"
            size="sm"
            icon="eye"
            aria-pressed={shown}
            aria-label={t`Show ${label}`}
            onClick={() => setShown((was) => !was)}
          >
            <Trans>Show</Trans>
          </Button>
          {value !== "" ? (
            <Button
              variant="secondary"
              size="sm"
              icon={copied ? "check" : "copy"}
              aria-label={copied ? t`${label} copied` : t`Copy ${label}`}
              onClick={() => {
                navigator.clipboard.writeText(value).then(
                  () => setCopied(true),
                  () => {},
                );
              }}
            >
              {copied ? <Trans>Copied</Trans> : <Trans>Copy</Trans>}
            </Button>
          ) : null}
          <Button variant="secondary" size="sm" onClick={generate}>
            <Trans>Generate</Trans>
          </Button>
        </div>
      ) : null}
      <button
        type="button"
        className="catalog-change catalog-own-back"
        aria-label={t`Use a generated ${label}`}
        onClick={onUseGenerated}
      >
        <Trans>Use generated</Trans>
      </button>
    </div>
  );
}
