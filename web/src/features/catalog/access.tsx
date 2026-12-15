// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  type CatalogInstall,
  ChangeService,
  DomainService,
  type Entry,
  type Input,
  InputType,
  Kind,
  Protocol,
  type ServiceInfo,
  ServiceService,
  StepUpAction,
  VariableService,
} from "@dockwell/api";
import { Button, ConnectionCard, type ConnectionItem, CopyButton, Icon, type IconName } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { type ReactNode, useEffect, useState } from "react";

import { sentence } from "../../lib/errors";
import { appOf, environmentOf, nameOf, valuesOf } from "../apps/app";
import { type EnvEdit, envEdits } from "../apps/envEdit";
import { useServices } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useAuthError } from "../auth/messages";
import { withStepUpIfAsked } from "../auth/stepUp";
import { useSignedIn } from "../auth/useAuthState";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useFleetView } from "../servers/useFleet";
import { useReveals } from "../variables/useReveal";
import "./Catalog.css";

/** One thing an install says of itself, as state, with what resolves it where something does. */
export interface Fact {
  key: string;
  icon: IconName;
  text: ReactNode;
  action?: ReactNode;
  /** What it's about, as an installed app's card labels its row; a note has none. */
  label?: string;
}

/** The facts as a list, each a line with its icon and, where there is one, its action. */
export function Facts({ facts, className }: { facts: readonly Fact[]; className?: string }) {
  if (facts.length === 0) return null;
  return (
    <ul className={className ?? "catalog-facts-list"}>
      {facts.map((f) => (
        <li key={f.key}>
          <Icon name={f.icon} size={14} />
          <span>{f.text}</span>
          {f.action ? <span className="catalog-fact-action">{f.action}</span> : null}
        </li>
      ))}
    </ul>
  );
}

/**
 * What an entry says of itself before it's installed, as lines of state rather than
 * steps (#426): how to sign in, who owns it first, what follows its domain, and its
 * notes. A store page and the install sheet show these.
 */
export function useEntryFacts(entry: Entry | undefined): Fact[] {
  const { t } = useLingui();
  if (!entry) return [];
  const out: Fact[] = [];
  const signIn = entry.signIn;
  const password = inputNamed(entry, signIn?.passwordInput);
  if (signIn) {
    const user = signIn.user || inputNamed(entry, signIn.userInput)?.label || "";
    const generated = password !== undefined && password.generate > 0;
    out.push({
      key: "sign-in",
      icon: "key",
      text: user
        ? generated
          ? t`Signs in as ${user}, with a password Dockwell generates and seals`
          : t`Signs in as ${user}`
        : generated
          ? t`Signs in with a key Dockwell generates and seals`
          : t`Signs in with a key you give`,
    });
  }
  if (entry.firstVisitorOwns) out.push({ key: "owns", icon: "user", text: t`Its first account is its owner` });
  if (entry.signups)
    out.push({
      key: "signups",
      icon: "users",
      text: t`Anyone who reaches it can make an account, until you close sign-ups`,
    });
  // What follows its domain is a fact, never the variables' raw names (#792).
  if (entry.addressVariables.length > 0)
    out.push({ key: "address", icon: "globe", text: t`Its links follow its domain` });
  // A mail server it needs, picked as it's installed (#792).
  for (const need of entry.needs.filter((n) => n.kind === Kind.SMTP)) {
    out.push({
      key: `need-${need.name}`,
      icon: "mail",
      text: need.optional ? t`Sends mail through a mail server, if you pick one` : t`Needs a mail server`,
    });
  }
  for (const [i, note] of entry.notes.entries()) out.push({ key: `note-${i}`, icon: "question", text: note });
  if (entry.firstSteps) out.push({ key: "first", icon: "arrow-right", text: entry.firstSteps });
  return out;
}

function inputNamed(entry: Entry, name: string | undefined): Input | undefined {
  return name ? entry.inputs.find((i) => i.name === name) : undefined;
}

/**
 * How to sign in to an installed app (#426): its user and its password, which a
 * passkey reveals in place, as a card to copy from rather than a sentence naming the
 * secret. Where the app keeps its password once set, it says where to change it.
 */
export function SignInCard({ entry, install }: { entry: Entry; install: CatalogInstall }) {
  const { t } = useLingui();
  const signIn = entry.signIn;
  const environment = install.environmentId;
  const secretName = signIn?.passwordInput ?? "";
  const variables = useQuery(VariableService.method.listVariables, { environment }, { enabled: secretName !== "" });
  const secretId = variables.data?.variables.find((v) => v.secret && v.name === secretName)?.id ?? "";
  const reveals = useReveals();
  const shown = secretId ? reveals.get(secretId) : {};
  const mayReveal = useMay()(VariableService.method.revealSecret, { environment });
  if (!signIn) return null;
  const userInput = inputNamed(entry, signIn.userInput);
  const user = signIn.user || install.pin?.values[signIn.userInput] || userInput?.defaultValue || "";
  const password = inputNamed(entry, secretName);
  const app = entry.name;
  const where = signIn.changedIn;
  const items: ConnectionItem[] = [
    ...(user ? [{ label: userInput?.type === InputType.EMAIL ? t`Email` : t`User`, value: user }] : []),
    ...(signIn.server ? [{ label: t`Server`, value: signIn.server }] : []),
  ];
  return (
    <ConnectionCard
      title={t`Sign in`}
      className="catalog-sign-in"
      items={items}
      secret={
        password
          ? {
              label: password.label || t`Password`,
              value: shown.value,
              busy: shown.busy ?? false,
              problem: shown.problem ?? (variables.error ? sentence(variables.error) : undefined),
              hint:
                password.setOnce && where ? t`Set as it first started: change it in ${app}, in ${where}` : undefined,
              revealOff: mayReveal.off.off,
              onReveal: () => {
                if (secretId) reveals.reveal(secretId);
              },
              onHide: () => {
                if (secretId) reveals.hide(secretId);
              },
            }
          : undefined
      }
    />
  );
}

/** Sets each variable a service has of its own, and has it use one of its environment's for one it doesn't. */
function setting(service: ServiceInfo, values: Readonly<Record<string, string>>): Map<string, EnvEdit> {
  const own = new Set(valuesOf(service).map((v) => v.name));
  return new Map(
    Object.entries(values).map(([name, value]): [string, EnvEdit] => [
      name,
      own.has(name) ? { op: "change", name, value } : { op: "add", name, value, secret: false },
    ]),
  );
}

/**
 * What an installed app says of itself as state, each with the action that resolves it
 * where there is one: closing sign-ups, and setting what follows its domain to the
 * domain it has, each a plan.
 */
export function useInstallFacts(
  entry: Entry | undefined,
  install: CatalogInstall | undefined,
  web: ServiceInfo | undefined,
): Fact[] {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const services = useServices().data ?? [];
  const mayPropose = useMay()(ChangeService.method.proposeChange, { environment: install?.environmentId ?? "" });
  const { servers } = useFleetView();
  const onLocalhost = useSignedIn()?.rpId === "localhost";
  const domains =
    useQuery(
      DomainService.method.listDomains,
      { environment: web ? environmentOf(web) : "", service: web ? nameOf(web) : "" },
      { enabled: web !== undefined },
    ).data?.domains ?? [];
  if (!entry || !install) return [];
  const app = entry.name;
  // What Open names: a companion by its label, such as Adminer; another service of a database's install by its name.
  const webName = web ? nameOf(web) : "";
  const tool =
    entry.companions.find((c) => c.service === webName)?.label ?? (entry.category === "databases" ? webName : app);
  const inEnvironment = (name: string) =>
    services.find((s) => environmentOf(s) === install.environmentId && nameOf(s) === name);
  const out: Fact[] = [];
  if (entry.firstVisitorOwns) {
    out.push({
      key: "owns",
      icon: "user",
      label: t`Owner`,
      text: domains.length > 0 ? t`Its first account` : t`Its first account: make yours before it has a domain`,
    });
  }
  const signups = entry.signups;
  const signupsService = signups ? inEnvironment(signups.service) : undefined;
  // Closed as the service runs, as an install with an owner Dockwell makes closes them (ADR 0105):
  // a state, with nothing to do.
  const signupsClosed =
    signups !== undefined &&
    signupsService !== undefined &&
    appOf(signupsService)?.env[signups.variable] === signups.closed;
  if (signups && signupsService && signupsClosed) {
    out.push({
      key: "signups",
      icon: "users",
      label: t`Sign-ups`,
      text: t({ message: "Closed", context: "sign-ups" }),
    });
  } else if (signups && signupsService) {
    const variable = signups.variable;
    const closed = signups.closed;
    out.push({
      key: "signups",
      icon: "users",
      label: t`Sign-ups`,
      text: t`Open to anyone who reaches it`,
      action: (
        <Button
          size="sm"
          variant="ghost"
          {...mayPropose.off}
          onClick={() =>
            sheet.open({
              kind: "propose",
              summary: t`Close sign-ups to ${app}`,
              edits: envEdits(signupsService, setting(signupsService, { [variable]: closed })),
            })
          }
        >
          <Trans>Close sign-ups</Trans>
        </Button>
      ),
    });
  }
  if (entry.addressVariables.length > 0 && install.address) {
    // Where it's reached, and what doesn't follow, are the control plane's to say
    // (ADR 0103; #779's check, N2): a variable that names {domain}, or nothing of the
    // address, follows a domain alone.
    const address = install.address.replace(/^https?:\/\//, "");
    const atDomain = !/^(localhost|[^:]*\.localhost)(:|$)/.test(address);
    const following = entry.addressVariables.filter(
      (a) => atDomain || (/\{(origin|host|scheme)\}/.test(a.value) && !a.value.includes("{domain}")),
    );
    const kept = install.addressKept;
    if (kept.length > 0) {
      // Each asked for as its entry writes it, which the control plane renders at the
      // app's address in the plan.
      const byService = new Map<string, Record<string, string>>();
      for (const a of entry.addressVariables) {
        if (!kept.includes(`${a.service}/${a.variable}`)) continue;
        byService.set(a.service, { ...byService.get(a.service), [a.variable]: a.value });
      }
      const edits = [...byService].flatMap(([name, values]) => {
        const service = inEnvironment(name);
        return service ? envEdits(service, setting(service, values)) : [];
      });
      out.push({
        key: "address",
        icon: "globe",
        label: t({ message: "Links", context: "catalog card" }),
        // What's kept is each variable as it was, which Set to changes; their names stay in the plan (#797).
        text: t`Not at ${address} yet`,
        action: (
          <Button
            size="sm"
            variant="ghost"
            {...mayPropose.off}
            onClick={() => sheet.open({ kind: "propose", summary: t`Point ${app} at ${address}`, edits })}
          >
            <Trans>Set to {address}</Trans>
          </Button>
        ),
      });
    } else if (following.length > 0) {
      // A fact, never the variables' raw names, as the Catalog page says it (#792, #797).
      out.push({
        key: "address",
        icon: "globe",
        label: t({ message: "Links", context: "catalog card" }),
        text: t`Follow its domain`,
      });
    } else {
      out.push({
        key: "address",
        icon: "globe",
        label: t({ message: "Links", context: "catalog card" }),
        text: t`Follow the domain you add`,
      });
    }
  }
  // Before a domain, it opens through the panel on localhost (ADR 0061), with a tunnel
  // one step away beside it, as an app that takes only its own address needs. On the
  // panel's domain, which doesn't open apps yet, the way in is the tunnel alone: a
  // command to copy with what only the panel knows filled in, not a paragraph.
  const local = web && domains.length === 0 ? appOf(web)?.ports.find((p) => p.hostIp === "127.0.0.1") : undefined;
  const server = servers?.find((s) => s.id === web?.deployments[0]?.serverId);
  const address = server?.address;
  if (local && web && (onLocalhost || address)) {
    const port = String(local.hostPort);
    out.push({
      key: "local",
      icon: "lock",
      label: t({ message: "Reach", context: "catalog card" }),
      text: t`Port ${port}, on this server alone until it has a domain`,
      action: onLocalhost ? (
        <OpenAppButton serviceId={web.id} environment={install.environmentId} port={local.containerPort} app={tool} />
      ) : undefined,
    });
    // The tunnel needs the server's address, which a server doesn't always know: a
    // row of its own, the command as it runs, and Copy.
    if (address) {
      const command = `ssh -N -L ${port}:127.0.0.1:${port} ${address}`;
      out.push({
        key: "tunnel",
        icon: "terminal",
        label: t`SSH tunnel`,
        text: <code>{command}</code>,
        action: (
          <CopyButton
            text={command}
            label={t`Copy the SSH tunnel command`}
            copiedLabel={t`SSH tunnel command copied`}
            variant="ghost"
          />
        ),
      });
    }
  } else if (web && onLocalhost) {
    // On localhost, any port it publishes over TCP opens through the panel, with a
    // domain or without: for an admin tool, that's still the safer way in.
    // With a domain, the domain is the way in, which the header opens (#797).
    const published =
      domains.length > 0 ? undefined : appOf(web)?.ports.find((p) => p.protocol !== Protocol.UDP && p.hostPort > 0);
    if (published) {
      const port = String(published.hostPort);
      out.push({
        key: "open",
        icon: "external",
        label: t({ message: "Reach", context: "catalog card" }),
        text: t`Published on port ${port}`,
        action: (
          <OpenAppButton
            serviceId={web.id}
            environment={install.environmentId}
            port={published.containerPort}
            app={tool}
          />
        ),
      });
    }
  }
  for (const [i, note] of entry.notes.entries()) out.push({ key: `note-${i}`, icon: "question", text: note });
  // A companion's notes, while it runs.
  for (const c of entry.companions)
    if (install.companions[c.service])
      for (const [i, note] of c.notes.entries())
        out.push({ key: `note-${c.service}-${i}`, icon: "question", text: note });
  if (entry.firstSteps) out.push({ key: "first", icon: "arrow-right", text: entry.firstSteps });
  return out;
}

/**
 * Opens a service's web UI through the panel, in a tab of its own (ADR 0061), once
 * a passkey confirms it, as revealing a secret takes one: an admin tool may sign in
 * whoever reaches it. The passkey can take longer than a browser lets a click open
 * a tab, so where the tab is held back, the address is a link to press, for the
 * minute it works.
 */
export function OpenAppButton({
  serviceId,
  environment,
  port,
  app,
  size = "sm",
}: {
  serviceId: string;
  /** The service's environment, by ID, whose role decides who may open it. */
  environment: string;
  port?: number;
  app: string;
  size?: "sm" | "md" | "lg";
}) {
  const { t } = useLingui();
  // As much as revealing a secret: a developer's, off with why for anyone else (ADR 0059, ADR 0061).
  const mayOpen = useMay()(ServiceService.method.openService, { environment });
  const transport = useTransport();
  const explain = useAuthError();
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string>();
  // The one-time address, while a held-back tab leaves it to a link.
  const [ready, setReady] = useState<string>();
  useEffect(() => {
    if (!ready) return;
    const gone = window.setTimeout(() => setReady(undefined), 60_000);
    return () => window.clearTimeout(gone);
  }, [ready]);
  const open = async () => {
    setProblem(undefined);
    setReady(undefined);
    setBusy(true);
    try {
      const client = createClient(ServiceService, transport);
      const res = await withStepUpIfAsked(transport, StepUpAction.OPEN_SERVICE, serviceId, (proof) =>
        client.openService({ id: serviceId, port: port ?? 0, proof }),
      );
      const tab = window.open("", "_blank");
      if (tab) {
        tab.opener = null;
        tab.location.href = res.url;
      } else {
        setReady(res.url);
      }
    } catch (err) {
      setProblem(explain(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <span className="catalog-open">
      {ready ? (
        <a
          className="catalog-link"
          href={ready}
          target="_blank"
          rel="noopener noreferrer"
          onClick={() => setReady(undefined)}
        >
          {t`Open ${app} in a new tab`}
        </a>
      ) : (
        <Button size={size} icon="external" loading={busy} onClick={() => void open()} {...mayOpen.off}>
          {t`Open ${app}`}
        </Button>
      )}
      {problem ? (
        <span className="catalog-open-problem" role="alert">
          {problem}
        </span>
      ) : null}
    </span>
  );
}
