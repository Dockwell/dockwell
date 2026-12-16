// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { createConnectQueryKey, useQuery, useTransport } from "@connectrpc/connect-query";
import {
  type Invite,
  type Member,
  MemberService,
  Protection,
  type Resource,
  ResourceService,
  Role,
  SettingsService,
  SignInKind,
  StepUpAction,
} from "@dockwell/api";
import {
  Button,
  Callout,
  Icon,
  Loading,
  Panel,
  PHONE_QUERY,
  SelectField,
  Skeleton,
  SkeletonRows,
  Switch,
  Table,
  type TableColumn,
  TextField,
  useMediaQuery,
  useTableOverflow,
} from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { type FormEvent, type ReactNode, useEffect, useId, useRef, useState } from "react";

import { formatDateTime } from "../../lib/format";
import { useTimeWords } from "../../lib/time";
import { PasskeyError } from "../../lib/webauthn";
import { useWidth } from "../../lib/width";
import { useMay } from "../auth/may";
import { useAuthError } from "../auth/messages";
import { withStepUpIfAsked } from "../auth/stepUp";
import { useSignedIn } from "../auth/useAuthState";
import { initials, useRoleName } from "../auth/user";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useControlPlaneNow } from "../servers/useFleet";
import { ActionMenu } from "../shell/ActionMenu";
import { EmptyState } from "../shell/EmptyState";
import { ListPager, type ListPlace, ListToolbar, sortableColumns, useListPlace, useRowMenu } from "../shell/ListTools";
import { type ListSearch, pagedRows, sortedRows } from "../shell/list";
import { Page } from "../shell/Page";
import { ReadFailed } from "../shell/ReadFailed";
import { CopyButton } from "../system/CopyCommand";
import { MemberMenu, useMemberActions } from "./MemberActions";
import "./Settings.css";

/**
 * Members, as Members.dc.html has them: who signs in, with their roles and how
 * they sign in, the invites that ask others to, and what each role may do
 * (ADR 0048, ADR 0049). With one person and no invite, the invite form waits
 * behind a button.
 */
export function MembersPage({ search, onSearch }: { search: MembersSearch; onSearch: (next: MembersSearch) => void }) {
  const { t } = useLingui();
  const list = useQuery(MemberService.method.listMembers, {});
  const phone = useMediaQuery(PHONE_QUERY);
  const members = list.data?.members ?? [];
  const invites = list.data?.invites ?? [];
  const place = useListPlace(search, onSearch, MEMBER_SORT_KEYS);
  const rows: Row[] = [
    ...members.map((member) => ({ id: member.user?.id ?? "", member })),
    ...invites.map((invite) => ({ id: invite.id, invite })),
  ];
  const listed = sortedRows(
    rows.filter(
      (row) =>
        (!search.role || rowRole(row) === search.role) &&
        `${row.member?.user?.name ?? ""} ${row.member?.user?.email ?? row.invite?.email ?? ""}`
          .toLowerCase()
          .includes(place.query),
    ),
    place.sort,
    (row, key) => {
      if (key === "role") return rowRole(row);
      if (key === "active")
        return row.member?.lastActiveTime ? timestampDate(row.member.lastActiveTime).getTime() : undefined;
      return row.member?.user?.name || row.invite?.email;
    },
  );
  const page = pagedRows(listed, place.page);
  const roles = useRoleOptions();
  const count = members.length;
  const withPasskeys = members.filter((m) => m.signIn.includes(SignInKind.PASSKEY)).length;
  const solo = count <= 1 && invites.length === 0;
  const [inviting, setInviting] = useState(false);
  const mayInvite = useMay()(MemberService.method.createInvite).allowed;
  // Before anyone else signs in, Invite someone opens the form, from a phone's header too (#795).
  const offersInvite = solo && !inviting && list.data !== undefined;

  let people: ReactNode;
  if (list.error && !list.data) {
    people = (
      <ReadFailed
        error={list.error}
        title={t`Dockwell can't say who signs in`}
        actions={
          <Button size="sm" icon="refresh" loading={list.isFetching} onClick={() => void list.refetch()}>
            <Trans>Try again</Trans>
          </Button>
        }
      />
    );
  } else if (!list.data) {
    people = phone ? (
      <Loading label={t`Loading who signs in`}>
        <div className="dw-panel">
          <SkeletonRows rows={2} lead="mark" end="pill" />
        </div>
      </Loading>
    ) : (
      <Table
        columns={[
          { key: "who", primary: true, header: t`Member`, render: () => null, skeleton: "titled" },
          { key: "role", header: t`Role`, render: () => null, skeleton: "pill" },
          { key: "signin", header: t`Sign-in`, render: () => null, skeleton: "short" },
          { key: "active", header: t`Last active`, render: () => null, skeleton: "short" },
          { key: "act", header: <span className="dw-sr">{t`Actions`}</span>, width: 112, render: () => null },
        ]}
        rows={[]}
        loading
        loadingRows={2}
        loadingLabel={t`Loading who signs in`}
      />
    );
  } else if (rows.length > 0 && listed.length === 0) {
    people = (
      <EmptyState
        icon="search"
        title={t`Nothing matches`}
        action={
          <Button
            onClick={() => {
              place.clearQuery();
              onSearch({ ...search, q: undefined, role: undefined, page: undefined });
            }}
          >
            <Trans>Clear the filter</Trans>
          </Button>
        }
      />
    );
  } else if (phone) {
    people = (
      <ul className="dw-panel tokens-list" aria-label={t`Who signs in`}>
        {page.rows.map((row) => (
          <li key={row.id} className="tokens-item">
            {row.member ? <MemberFacts member={row.member} /> : <InviteFacts invite={row.invite} />}
          </li>
        ))}
      </ul>
    );
  } else {
    people = <MembersTable rows={page.rows} place={place} places={!solo} />;
  }

  const invitesWord =
    invites.length === 0 ? "" : invites.length === 1 ? t`1 open invite` : t`${invites.length} open invites`;
  const lead = !list.data
    ? undefined // never "nobody" while it loads or can't be read
    : count === 1
      ? invitesWord
        ? t`1 person signs in to this install · ${invitesWord}`
        : t`1 person signs in to this install, its owner`
      : invitesWord
        ? t`${count} people sign in to this install · ${invitesWord}`
        : t`${count} people sign in to this install`;

  return (
    <Page
      width="narrow"
      title={t`Members`}
      lead={lead}
      back="/settings"
      actions={
        offersInvite ? (
          <Button icon="plus" onClick={() => setInviting(true)}>
            <Trans>Invite someone</Trans>
          </Button>
        ) : undefined
      }
      phoneAction={
        // As Servers has Add server: an icon, for whoever may invite.
        offersInvite && mayInvite ? (
          <button
            type="button"
            className="mobile-header-button"
            aria-label={t`Invite someone`}
            onClick={() => setInviting(true)}
          >
            <Icon name="plus" size={20} />
          </button>
        ) : undefined
      }
    >
      {list.data && (!solo || inviting) ? (
        <InvitePanel
          members={members}
          confirmed={
            list.data.protectionsConfirmTime
              ? { at: timestampDate(list.data.protectionsConfirmTime), by: list.data.protectionsConfirmedBy }
              : undefined
          }
        />
      ) : null}
      <section className="tokens-section" aria-labelledby="members-people">
        <div className="cp-section-head">
          <h2 id="members-people" className="dw-text-heading">
            <Trans>People</Trans>
          </h2>
          {list.data ? (
            <span className="settings-meta">
              {withPasskeys === count
                ? t`all sign in with a passkey`
                : t`${withPasskeys} of ${count} sign in with a passkey`}
            </span>
          ) : list.isPending ? (
            <Skeleton text="caption" width={160} />
          ) : null}
        </div>
        {rows.length > 1 || place.query || search.role ? (
          <ListToolbar place={place} label={t`Filter members`}>
            {search.role || new Set(rows.map(rowRole)).size > 1 ? (
              <SelectField
                size="sm"
                aria-label={t`Role`}
                value={String(search.role ?? "")}
                options={[{ value: "", label: t`Every role` }, ...roles]}
                onChange={(event) =>
                  onSearch({
                    ...search,
                    role: (Number(event.target.value) || undefined) as Role | undefined,
                    page: undefined,
                  })
                }
              />
            ) : null}
          </ListToolbar>
        ) : null}
        {people}
        <ListPager page={page} onPage={place.setPage} />
      </section>
      {/* What each role can, the whole width, so its labels stay on a line; how you sign
          in is yours, on Profile and security (#801). */}
      {solo && !inviting ? null : <RolesCan />}
    </Page>
  );
}

/** The roles an invite offers, as the API names them; nobody is invited as owner. */
const INVITE_ROLES = [Role.ADMIN, Role.DEVELOPER, Role.VIEWER] as const;

const roleNames: Record<number, string> = {
  [Role.ADMIN]: "admin",
  [Role.DEVELOPER]: "developer",
  [Role.VIEWER]: "viewer",
};

/**
 * Invites someone by email with a role in a place, confirmed with a passkey
 * bound to all three, and shows the link it makes once: Dockwell sends no mail.
 * The link is at the panel's domain, so without one this says how to give it
 * one instead.
 */
function InvitePanel({
  members,
  confirmed,
}: {
  members: readonly Member[];
  /** When someone confirmed which environments are protected, and who: the first invite waits for it. */
  confirmed: { at: Date; by: string } | undefined;
}) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const queryClient = useQueryClient();
  const explain = useAuthError();
  const domain = useSignedIn()?.domain ?? "";
  const projects = useQuery(ResourceService.method.listResources, { kind: "project" });
  const admin = useRoleName(Role.ADMIN);
  const developer = useRoleName(Role.DEVELOPER);
  const viewer = useRoleName(Role.VIEWER);
  const [email, setEmail] = useState("");
  const [role, setRole] = useState<Role>(Role.DEVELOPER);
  const [project, setProject] = useState("");
  const [invalid, setInvalid] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<unknown>();
  const [sent, setSent] = useState<{ email: string; link: string; until?: Date }>();
  // Before anyone else signs in, the owner checks which environments are
  // protected, as that decides whose changes wait (ADR 0049).
  const first = members.length <= 1;
  const protectionChecked = confirmed !== undefined;
  const [protectionUnchecked, setProtectionUnchecked] = useState(false);
  const may = useMay();

  if (!domain) {
    // Set from the panel (ADR 0063), by whoever may; for anyone else, the state alone.
    return (
      <Callout
        tone="info"
        title={t`Invites need the panel's domain`}
        actions={
          may(SettingsService.method.setPanelDomain, { install: true }).allowed ? (
            <Link to="/settings/general" className="dw-btn dw-btn-sm">
              <span>
                <Trans>Set the panel's domain</Trans>
              </span>
            </Link>
          ) : undefined
        }
      />
    );
  }

  const list = projects.data?.resources ?? [];
  // Checked as it's typed: someone who signs in already isn't invited again.
  const typed = email.trim();
  const taken = members.some((m) => m.user?.email.toLowerCase() === typed.toLowerCase());
  // A place to choose shows once there's more than one project, and an admin
  // holds the whole install (ADR 0049).
  const choosePlace = list.length > 1 && role !== Role.ADMIN;
  const place = choosePlace ? project : "";
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    // As typed: the control plane writes it its one way, in small letters, for the passkey's
    // target and for the invite alike, so the two can't differ over a letter such as İ.
    const address = email.trim();
    if (!/^[^\s@]+@[^\s@]+$/.test(address)) {
      setInvalid(t`Enter an email address, such as ada@example.com.`);
      return;
    }
    if (taken) return;
    setInvalid(undefined);
    if (first && !protectionChecked) {
      setProtectionUnchecked(true);
      return;
    }
    setBusy(true);
    setProblem(undefined);
    try {
      const target = `${address} ${roleNames[role]} ${place || "install"}`;
      const client = createClient(MemberService, transport);
      const res = await withStepUpIfAsked(transport, StepUpAction.INVITE, target, (proof) =>
        client.createInvite({ email: address, role, project: place, proof }),
      );
      setSent({
        // As the control plane wrote it, which is who the invite is for.
        email: res.invite?.email || address,
        link: res.link,
        until: res.invite?.expireTime ? timestampDate(res.invite.expireTime) : undefined,
      });
      setEmail("");
      await queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: MemberService.method.listMembers, cardinality: "finite" }),
      });
    } catch (err) {
      setProblem(err instanceof PasskeyError && err.problem === "cancelled" ? undefined : err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="dw-panel members-invite" aria-label={t`Invite people`}>
      {first ? (
        <ProtectionCheck projects={list} confirmed={confirmed} unchecked={protectionUnchecked && !protectionChecked} />
      ) : null}
      <form className="members-invite-form" onSubmit={(e) => void submit(e)} noValidate>
        <div className="members-invite-email">
          <TextField
            label={t`Invite by email`}
            type="email"
            icon="mail"
            placeholder="name@example.com"
            value={email}
            onChange={(e) => {
              setEmail(e.target.value);
              setInvalid(undefined);
            }}
            autoComplete="off"
            error={taken ? t`${typed} signs in here already.` : invalid}
          />
        </div>
        <SelectField
          label={t`Role`}
          value={String(role)}
          onChange={(e) => setRole(Number(e.target.value) as Role)}
          options={INVITE_ROLES.map((r) => ({
            value: String(r),
            label: r === Role.ADMIN ? admin : r === Role.DEVELOPER ? developer : viewer,
          }))}
        />
        <SelectField
          label={t`Projects`}
          value={place}
          disabled={!choosePlace}
          onChange={(e) => setProject(e.target.value)}
          options={[
            { value: "", label: t`This install` },
            ...(choosePlace
              ? list.map((p) => ({ value: p.id, label: p.displayName || p.resource?.name || p.id }))
              : []),
          ]}
        />
        <Button type="submit" variant="primary" icon="plus" loading={busy}>
          <Trans>Invite</Trans>
        </Button>
      </form>
      <p className="members-invite-note">
        <Trans>
          You get a link to send them. They accept at <code>{domain}</code> with a passkey.
        </Trans>
      </p>
      {problem ? (
        <Callout tone="critical" title={t`Nobody was invited`}>
          {explain(problem)}
        </Callout>
      ) : null}
      {sent ? (
        <Callout
          tone="healthy"
          title={t`Send this link to ${sent.email}`}
          actions={<CopyButton text={sent.link} label={t`Copy link`} copiedLabel={t`Link copied`} />}
        >
          <code className="members-link">{sent.link}</code>{" "}
          {sent.until ? (
            <Trans>Works once, until {formatDateTime(sent.until, i18n.locale)}. It isn't shown again.</Trans>
          ) : null}
        </Callout>
      ) : null}
    </section>
  );
}

/**
 * Each environment and whether it's protected, for the owner to check before
 * anyone else signs in (ADR 0049): a developer's change in a protected one
 * waits for an admin or the owner. Protecting one, or no longer, is a change
 * like any other, planned in the plan sheet.
 */
function ProtectionCheck({
  projects,
  confirmed,
  unchecked,
}: {
  projects: readonly Resource[];
  /** When someone confirmed them, and who, as the control plane has it on record. */
  confirmed: { at: Date; by: string } | undefined;
  /** Inviting was asked for before they were confirmed. */
  unchecked: boolean;
}) {
  const { t, i18n } = useLingui();
  const sheet = useChangeSheet();
  const explain = useAuthError();
  const transport = useTransport();
  const queryClient = useQueryClient();
  const [confirming, setConfirming] = useState(false);
  const [problem, setProblem] = useState<unknown>();
  const [reviewing, setReviewing] = useState(false);
  const listId = useId();
  const confirmButton = useRef<HTMLButtonElement>(null);
  // Inviting before this was confirmed brings you to the button that does it.
  useEffect(() => {
    if (unchecked) confirmButton.current?.focus();
  }, [unchecked]);
  // On record, in the audit log, with how each environment stood: the first invite is refused without it.
  const confirm = async () => {
    setConfirming(true);
    setProblem(undefined);
    try {
      await createClient(MemberService, transport).confirmProtections({});
      await queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: MemberService.method.listMembers, cardinality: "finite" }),
      });
    } catch (err) {
      setProblem(err);
    } finally {
      setConfirming(false);
    }
  };
  const environments = useQuery(ResourceService.method.listResources, { kind: "environment" });
  const several = projects.length > 1;
  const projectName = (id: string) => {
    const p = projects.find((r) => r.id === id);
    return p ? p.displayName || p.resource?.name || id : id;
  };
  const named = (env: Resource) => {
    const name = env.displayName || env.resource?.name || env.id;
    return several ? t`${name} in ${projectName(env.resource?.scope ?? "")}` : name;
  };
  const change = (env: Resource) => {
    const where = named(env);
    sheet.open({
      kind: "propose",
      summary: env.protected ? t`Stop protecting ${where}` : t`Protect ${where}`,
      edits: [
        {
          resource: { kind: "environment", scope: env.resource?.scope ?? "", name: env.resource?.name ?? "" },
          // An environment's spec is its display name and its protection, so
          // this keeps the one and changes the other.
          spec: {
            kind: {
              case: "environment",
              value: {
                displayName: env.displayName,
                protection: env.protected ? Protection.OPEN : Protection.PROTECTED,
              },
            },
          },
        },
      ],
    });
  };

  const all = environments.data?.resources ?? [];
  const shielded = all.filter((env) => env.protected).length;
  const open = all.length - shielded;

  let list: ReactNode;
  if (environments.error && !environments.data) {
    list = (
      <p className="members-problem" role="alert">
        {t`Dockwell can't list the environments: ${explain(environments.error)}`}{" "}
        <Button size="sm" variant="ghost" icon="refresh" onClick={() => void environments.refetch()}>
          <Trans>Try again</Trans>
        </Button>
      </p>
    );
  } else if (!environments.data) {
    list = (
      <Loading label={t`Loading the environments`}>
        <SkeletonRows rows={2} lines={1} end="pill" dense className="members-skeleton-rows" />
      </Loading>
    );
  } else {
    list = (
      <ul className="members-protection-list" aria-label={t`Environments`}>
        {environments.data.resources.map((env) => (
          <li key={env.id} className="members-protection-item">
            <span className="members-protection-name">{named(env)}</span>
            <span className={env.protected ? "dw-tag dw-tag-words" : "members-muted"}>
              {env.protected ? t`Protected` : t({ message: "Open", context: "an environment that isn't protected" })}
            </span>
            {/* As Settings draws it: switching opens a plan, and it shows the change once applied. */}
            <Switch checked={env.protected} onChange={() => change(env)} aria-label={t`Protect ${named(env)}`} />
          </li>
        ))}
      </ul>
    );
  }

  const label = all.length === 0 ? t`Confirm: no environments yet` : t`Confirm: ${shielded} protected, ${open} open`;
  if (confirmed) {
    return (
      <p className="members-protection-ok">
        <Icon name="check" size={14} />
        {t`Protection confirmed by ${confirmed.by}, ${formatDateTime(confirmed.at, i18n.locale)}`}
      </p>
    );
  }
  return (
    <div className="members-protection">
      {/* One state with its action in it; the environments are one step away (the interaction principles). */}
      <Callout
        tone={unchecked ? "warning" : "info"}
        title={t`Protected environments aren't confirmed`}
        actions={
          <>
            <Button
              size="sm"
              variant="ghost"
              aria-expanded={reviewing}
              aria-controls={listId}
              onClick={() => setReviewing(!reviewing)}
            >
              <Trans>Review</Trans>
            </Button>
            <Button
              ref={confirmButton}
              size="sm"
              icon="check"
              loading={confirming}
              aria-invalid={unchecked || undefined}
              disabled={!environments.data}
              onClick={() => void confirm()}
            >
              {label}
            </Button>
          </>
        }
      />
      {reviewing || (environments.error && !environments.data) ? <div id={listId}>{list}</div> : null}
      {problem ? (
        <p className="members-problem" role="alert">
          {explain(problem)}
        </p>
      ) : null}
    </div>
  );
}

/** A person's avatar, name and email, with "You" beside the person asking. */
function Person({ member, folded }: { member: Member; folded?: ReactNode }) {
  const { t } = useLingui();
  const name = member.user?.name ?? "";
  return (
    <span className="members-person">
      <span className="members-avatar" aria-hidden="true">
        {initials(name)}
      </span>
      <span className="dw-cell">
        <span className="dw-cell-title">
          {name}
          {member.you ? <span className="members-you">{t`You`}</span> : null}
        </span>
        <span className="dw-cell-sub">{member.user?.email}</span>
        {member.githubLogin ? <span className="dw-cell-sub">{t`GitHub @${member.githubLogin}`}</span> : null}
        {/* For someone who joined with an invite: on whose word, and from where (ADR 0049). */}
        {member.invitedBy ? (
          <span className="dw-cell-sub members-joined">
            {member.joinedFrom
              ? t`Invited by ${member.invitedBy} · joined from ${member.joinedFrom}`
              : t`Invited by ${member.invitedBy}`}
          </span>
        ) : null}
        {folded}
      </span>
    </span>
  );
}

/**
 * How a person signs in, in a few words: yours in full, as it's yours to see, and
 * anyone else's by its kinds alone (ADR 0048).
 */
function useSignInWords(): (member: Member) => string {
  const { t } = useLingui();
  return (m) => {
    if (m.you) {
      const keys = m.passkeys === 1 ? t`1 passkey` : t`${m.passkeys} passkeys`;
      if (m.codesLocked) return t`${keys}, with codes locked`;
      return m.authenticator ? t`${keys} and an authenticator app` : keys;
    }
    const passkey = m.signIn.includes(SignInKind.PASSKEY);
    const app = m.signIn.includes(SignInKind.AUTHENTICATOR_APP);
    if (passkey && app) return t`Passkey and authenticator app`;
    if (passkey) return t`Passkey`;
    if (app) return t`Authenticator app`;
    return t`No way in that works now`;
  };
}

/** When a person was last active: now, a time ago, or not signed in anywhere. */
function useLastActive(): (member: Member) => string {
  const { t } = useLingui();
  const words = useTimeWords();
  const now = useControlPlaneNow(60_000);
  return (m) => {
    if (m.you) return t`Now`;
    if (!m.lastActiveTime) return t`Not signed in`;
    return words.ago(timestampDate(m.lastActiveTime), now);
  };
}

/** When a person was last active, said with what it is, for a line under their name: "Active 42 min ago". */
function useLastActiveNamed(): (member: Member) => string {
  const { t } = useLingui();
  const words = useTimeWords();
  const now = useControlPlaneNow(60_000);
  return (m) => {
    if (m.you) return t`Active now`;
    if (!m.lastActiveTime) return t`Not signed in`;
    const ago = words.ago(timestampDate(m.lastActiveTime), now);
    return t`Active ${ago}`;
  };
}

function RoleTag({ role }: { role: Role }) {
  const name = useRoleName(role);
  return <span className="dw-tag dw-tag-words members-role">{name || "–"}</span>;
}

/** A row of the table: a member by their user's ID, or an open invite by its ID. */
export interface MembersSearch extends ListSearch {
  role?: Role;
}

const MEMBER_SORT_KEYS = ["who", "role", "active"] as const;

function useRoleOptions() {
  const owner = useRoleName(Role.OWNER);
  const admin = useRoleName(Role.ADMIN);
  const developer = useRoleName(Role.DEVELOPER);
  const viewer = useRoleName(Role.VIEWER);
  return [
    { value: String(Role.OWNER), label: owner },
    { value: String(Role.ADMIN), label: admin },
    { value: String(Role.DEVELOPER), label: developer },
    { value: String(Role.VIEWER), label: viewer },
  ];
}

function rowRole(row: Row): Role {
  return row.member ? roleOf(row.member) : row.invite.role;
}

type Row = { id: string; member: Member; invite?: undefined } | { id: string; invite: Invite; member?: undefined };

/** Where an invite gives its role: the whole install, which has no project ID, or its project by name. */
function useInvitePlace(): (invite: Invite) => string {
  const { t } = useLingui();
  return (invite) => (invite.projectId === "" ? t`All projects` : invite.projectName || t`A project that's gone`);
}

/** Where someone holds a role: the whole install, or their projects by name. */
function usePlacesOf(): (m: Member) => string {
  const { t } = useLingui();
  return (m) => {
    if ((m.user?.role ?? Role.UNSPECIFIED) !== Role.UNSPECIFIED) return t`All projects`;
    return m.grants.map((g) => g.projectName).join(", ") || "–";
  };
}

/** Someone's role: on the whole install, or the highest they hold in a project. */
function roleOf(m: Member): Role {
  const install = m.user?.role ?? Role.UNSPECIFIED;
  if (install !== Role.UNSPECIFIED) return install;
  return m.grants.some((g) => g.role === Role.DEVELOPER) ? Role.DEVELOPER : (m.grants[0]?.role ?? Role.UNSPECIFIED);
}

/** An open invite, as a person-to-be: the email, and who invited them, when. */
function InvitedPerson({ invite, folded }: { invite: Invite; folded?: ReactNode }) {
  const { t } = useLingui();
  const words = useTimeWords();
  const now = useControlPlaneNow(60_000);
  const when = invite.createTime ? words.ago(timestampDate(invite.createTime), now) : "";
  return (
    <span className="members-person">
      <span className="members-avatar members-avatar-invite" aria-hidden="true">
        <Icon name="mail" size={14} />
      </span>
      <span className="dw-cell">
        <span className="dw-cell-title">{invite.email}</span>
        <span className="dw-cell-sub members-invited">{t`Invited by ${invite.invitedBy} ${when}`}</span>
        {folded}
      </span>
    </span>
  );
}

const DAY = 86_400_000;

/** When an open invite stops working. */
function useExpires(): (invite: Invite) => string {
  const { t } = useLingui();
  const words = useTimeWords();
  const now = useControlPlaneNow(60_000);
  return (i) => {
    if (!i.expireTime) return "";
    // To the nearest day once it's a day or more off, as a week reads "7 days", not "6 days".
    const left = timestampDate(i.expireTime).getTime() - now;
    return t`Expires in ${words.span(left >= DAY ? Math.round(left / DAY) * DAY : left)}`;
  };
}

/** Stops an open invite working, once a second press says so: its link stops at once, and can't come back. */
function RevokeInvite({ invite }: { invite: Invite }) {
  const { t } = useLingui();
  const transport = useTransport();
  const queryClient = useQueryClient();
  const explain = useAuthError();
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<string>();
  const revoke = async () => {
    setBusy(true);
    setProblem(undefined);
    try {
      await createClient(MemberService, transport).revokeInvite({ id: invite.id });
      await queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: MemberService.method.listMembers, cardinality: "finite" }),
      });
    } catch (err) {
      setProblem(explain(err));
      setConfirming(false);
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      {confirming ? (
        <>
          <Button
            variant="danger"
            size="sm"
            loading={busy}
            onClick={() => void revoke()}
            aria-label={t`Revoke the invite for ${invite.email}: its link stops working`}
          >
            <Trans>Revoke</Trans>
          </Button>
          <Button variant="ghost" size="sm" onClick={() => setConfirming(false)}>
            <Trans>Keep</Trans>
          </Button>
        </>
      ) : (
        <Button
          variant="ghost"
          size="sm"
          icon="x"
          onClick={() => setConfirming(true)}
          aria-label={t`Revoke the invite for ${invite.email}`}
        >
          <Trans>Revoke</Trans>
        </Button>
      )}
      {problem ? (
        <span className="members-problem" role="alert">
          {problem}
        </span>
      ) : null}
    </>
  );
}

function MembersTable({
  rows,
  place,
  places,
}: {
  rows: readonly Row[];
  place: ListPlace;
  /** Whether to show where each holds their role: not while one person signs in, alone (ADR 0049). */
  places: boolean;
}) {
  const { t } = useLingui();
  const signIn = useSignInWords();
  const lastActive = useLastActive();
  const placesOf = usePlacesOf();
  const invitePlace = useInvitePlace();
  const expires = useExpires();
  const { menuFor, sheet } = useMemberActions();
  const menu = useRowMenu<Row>();
  const [place_, width] = useWidth<HTMLDivElement>();
  // Beside Settings' own menu the list can be too narrow for every column: how each signs
  // in and when they were last active go under their name, as a phone's cards have them.
  const narrow = width !== undefined && width < NARROW_MEMBERS;
  const signInCell = (r: Row) =>
    r.member ? (
      <span className="audit-source">
        <Icon name="key" size={14} />
        {signIn(r.member)}
      </span>
    ) : (
      <span className="members-muted">{t`Not accepted yet`}</span>
    );
  const activeWords = (r: Row) => (r.member ? lastActive(r.member) : expires(r.invite));
  const activeNamed = useLastActiveNamed();
  const folded = (r: Row) =>
    narrow ? (
      <span className="dw-cell-sub members-folded">
        {signInCell(r)}
        {/* Named, as the column's head named it: "Active 42 min ago" (the review's L3). An invite says when it ends. */}
        <span className="members-folded-active">{r.member ? activeNamed(r.member) : activeWords(r)}</span>
      </span>
    ) : null;
  const columns: TableColumn<Row>[] = [
    {
      key: "who",
      primary: true,
      header: t`Member`,
      render: (r) =>
        r.member ? (
          <Person member={r.member} folded={folded(r)} />
        ) : (
          <InvitedPerson invite={r.invite} folded={folded(r)} />
        ),
    },
    {
      key: "role",
      header: narrow && places ? t`Role and projects` : t`Role`,
      width: narrow && places ? 132 : 112,
      // Where the list is narrow, where each holds it goes under the role, so nothing need scroll.
      render: (r) =>
        narrow && places ? (
          <span className="members-role-where">
            <RoleTag role={r.member ? roleOf(r.member) : r.invite.role} />
            <span className="dw-cell-sub">{r.member ? placesOf(r.member) : invitePlace(r.invite)}</span>
          </span>
        ) : (
          <RoleTag role={r.member ? roleOf(r.member) : r.invite.role} />
        ),
    },
    ...(places && !narrow
      ? [
          {
            key: "projects",
            header: t`Projects`,
            width: 140,
            render: (r: Row) => (r.member ? placesOf(r.member) : invitePlace(r.invite)),
          },
        ]
      : []),
    ...(narrow
      ? []
      : [
          { key: "signin", header: t`Sign-in`, width: 220, className: "members-signin", render: signInCell },
          { key: "active", header: t`Last active`, width: 140, align: "right" as const, render: activeWords },
        ]),
    {
      key: "act",
      header: <span className="dw-sr">{t`Actions`}</span>,
      width: 168,
      align: "right",
      render: (r) =>
        r.invite ? (
          <RevokeInvite invite={r.invite} />
        ) : r.member.you ? (
          <Link to="/profile" className="dw-btn dw-btn-ghost dw-btn-sm">
            <span>
              <Trans>Profile and security</Trans>
            </span>
          </Link>
        ) : (
          <ActionMenu {...menuFor(r.member)} />
        ),
    },
  ];
  return (
    <div ref={place_}>
      <Table
        className="members-table"
        columns={sortableColumns(columns, place, MEMBER_SORT_KEYS)}
        rows={rows}
        rowHasContextMenu={(row) => !!row.member && menuFor(row.member).actions.length > 0}
        onRowContextMenu={(row, at, el) => {
          if (row.member) menu.open(row, at, el, menuFor(row.member));
        }}
        caption={t`Who signs in to this install`}
      />
      {menu.element}
      {sheet}
    </div>
  );
}

/** Narrower than this, the members list puts how each signs in and when they were last active under their name, and where each holds their role under it. */
const NARROW_MEMBERS = 900;

/** A person as a phone shows them: a stacked row. */
function MemberFacts({ member }: { member: Member }) {
  const { t } = useLingui();
  const signIn = useSignInWords();
  const lastActive = useLastActive();
  const placesOf = usePlacesOf();
  return (
    <div className="tokens-facts">
      <Person member={member} />
      <dl className="settings-facts tokens-facts-list">
        <dt>{t`Role`}</dt>
        <dd>
          <RoleTag role={roleOf(member)} />
        </dd>
        <dt>{t`Projects`}</dt>
        <dd>{placesOf(member)}</dd>
        <dt>{t`Sign-in`}</dt>
        <dd>{signIn(member)}</dd>
        <dt>{t`Last active`}</dt>
        <dd>{lastActive(member)}</dd>
      </dl>
      <MemberMenu member={member} />
    </div>
  );
}

/** An open invite as a phone shows it. */
function InviteFacts({ invite }: { invite: Invite }) {
  const { t } = useLingui();
  const invitePlace = useInvitePlace();
  const expires = useExpires();
  return (
    <div className="tokens-facts">
      <InvitedPerson invite={invite} />
      <dl className="settings-facts tokens-facts-list">
        <dt>{t`Role`}</dt>
        <dd>
          <RoleTag role={invite.role} />
        </dd>
        <dt>{t`Projects`}</dt>
        <dd>{invitePlace(invite)}</dd>
        <dt>{t`Expires`}</dt>
        <dd>{expires(invite)}</dd>
      </dl>
      <RevokeInvite invite={invite} />
    </div>
  );
}

/** What each role may do, as ADR 0049's table has it. */
/** The roles RolesCan compares, in its columns' order. */
const ROLE_COLUMNS = ["owner", "admin", "developer", "viewer"] as const;

function RolesCan() {
  const { t } = useLingui();
  // On a narrow panel it scrolls, the permission staying in sight and an edge saying there's more.
  const scroll = useRef<HTMLDivElement>(null);
  useTableOverflow(scroll);
  const owner = useRoleName(Role.OWNER);
  const admin = useRoleName(Role.ADMIN);
  const developer = useRoleName(Role.DEVELOPER);
  const viewer = useRoleName(Role.VIEWER);
  const yes = <Icon name="check" size={16} label={t`Yes`} />;
  const no = (
    <span className="members-muted">
      <span aria-hidden="true">–</span>
      <span className="dw-sr">{t`No`}</span>
    </span>
  );
  // Short enough to compare at a glance: a developer and a viewer hold their
  // projects, which their columns say once, so a cell is yes, no or two words.
  const rows: [string, ReactNode, ReactNode, ReactNode, ReactNode][] = [
    [t`Read apps, activity and logs`, yes, yes, yes, yes],
    [t`Change open environments`, yes, yes, yes, no],
    [t`Change protected environments`, yes, yes, <span key="w">{t`Waits for an admin`}</span>, no],
    [t`Reveal secrets`, yes, yes, <span key="o">{t`Open only`}</span>, no],
    [t`Servers, projects and settings`, yes, yes, no, no],
    [t`Invite and change roles`, yes, <span key="u">{t`Up to admin`}</span>, no, no],
    [t`Transfer ownership`, yes, no, no, no],
  ];
  const theirs = t`their projects`;
  return (
    <Panel title={t`What each role can do`} flush className="settings-panel">
      <div className="members-can-scroll dw-table-scroll" ref={scroll}>
        <table className="dw-table dw-table-compact members-can">
          <caption className="dw-sr">{t`What each role can do`}</caption>
          <thead>
            <tr>
              <th scope="col" className="is-primary is-pinned-start is-pinned-start-edge">
                {t`Permission`}
              </th>
              {[owner, admin, developer, viewer].map((name, i) => (
                <th key={name} scope="col" className="members-col">
                  {name}
                  {i >= 2 ? <span className="members-col-sub">{theirs}</span> : null}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {rows.map(([row, ...cells]) => (
              <tr key={row}>
                <th scope="row" className="is-primary is-pinned-start is-pinned-start-edge">
                  {row}
                </th>
                {cells.map((cell, i) => (
                  <td key={ROLE_COLUMNS[i]} className="members-col">
                    {cell}
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </Panel>
  );
}
