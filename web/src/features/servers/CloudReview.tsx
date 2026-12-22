// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type CloudServer, ServerService, type UnresolvedCloudCreate } from "@dockwell/api";
import { Button, Callout, cx, Icon, Sheet } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { useState } from "react";
import { RouterButtonLink } from "../../lib/links";
import "../apps/Apps.css";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useDnsProviders } from "../dns/dns";
import { PROVIDER_HOLD } from "../dns/GuardedDns";
import { providerTitle, useCloudAccounts, useCloudReview } from "./ProvisionServer";

/** Where each provider lists its servers, to check one Dockwell retired. */
const CONSOLES: Record<string, string> = {
  digitalocean: "https://cloud.digitalocean.com/droplets",
  vultr: "https://my.vultr.com/",
};

/**
 * What may be billed at a provider other than Hetzner (ADR 0146), each until
 * the provider confirms it gone: for an admin, each create whose answer was
 * lost, with Review; each deletion a resolution named that isn't confirmed,
 * with why; each server left behind, with Review deletion; and each server
 * kept outside the fleet, with what it costs and Delete at the provider; and
 * each server retired under a revoked key, connected or not, with the
 * provider's console to check it. Anyone else sees counts.
 */
export function CloudReviewRows({ provider, inFleet }: { provider: string; inFleet: (serverId: string) => boolean }) {
  const { t } = useLingui();
  const accounts = useCloudAccounts();
  const summary = accounts.data?.providers.find((p) => p.provider === provider);
  const admin = useMay()(ServerService.method.listCloudReview, { install: true }).allowed;
  const review = useCloudReview(
    provider,
    admin && !!summary && (summary.connected || summary.needsReview > 0 || summary.servers > 0 || summary.retired > 0),
  );
  const deleting = (review.data?.unresolved ?? []).some((u) => u.deleting.length > 0);
  // A restore's hold keeps deletions waiting until provider work resumes (#1296).
  const held = !!useDnsProviders(deleting).data?.dnsWorkHeld;
  const title = providerTitle(provider);
  const [resolving, setResolving] = useState<UnresolvedCloudCreate | undefined>();
  if (!summary) return null;
  const refresh = () => {
    void accounts.refetch();
    void review.refetch();
  };
  if (!admin) {
    const count = summary.needsReview;
    const kept = summary.kept;
    const retired = summary.retired;
    return (
      <>
        {count > 0 && <Callout tone="warning" title={t`Needs an admin's review`}>{t`${count} at ${title}`}</Callout>}
        {retired > 0 && (
          <Callout tone="warning" title={t`Retired, may still be billed`}>{t`${retired} at ${title}`}</Callout>
        )}
        {kept > 0 && (
          <Callout tone="info" title={t`Kept outside the fleet`}>{t`${kept} at ${title}, billed there`}</Callout>
        )}
      </>
    );
  }
  const servers = review.data?.servers ?? [];
  const left = servers.filter(
    (s) => !s.retired && (s.cleanupNeeded || (!s.kept && s.serverId && !inFleet(s.serverId))),
  );
  const kept = servers.filter((s) => s.kept && !s.cleanupNeeded && !s.retired);
  const retired = servers.filter((s) => s.retired);
  return (
    <>
      {(review.data?.unresolved ?? []).map((u) => {
        const name = u.name;
        if (u.domain) {
          const domain = u.domain;
          // A retired receipt can share its domain with a new live entry.
          // Never link its billing warning to the new entry's actions.
          if (u.failure.startsWith("Retired")) {
            const ip = u.failure.match(/(?:[0-9]+\.){3}[0-9]+/)?.[0];
            return (
              <Callout key={u.receipt} tone="warning" title={t`${domain} was retired at ${title}`}>
                {ip ? t`${ip} may still be billed at DigitalOcean.` : t`An unassigned address can still be billed.`}
              </Callout>
            );
          }
          const entry = review.data?.entries.find((e) => e.name === domain);
          const ip = entry?.addresses[0];
          if (entry?.cleanupNeeded || entry?.needsReview || u.deleting.length > 0)
            return (
              <Callout
                key={u.receipt}
                tone="warning"
                title={t`Reserved IP for ${domain}`}
                actions={
                  entry &&
                  !u.deleting.length && (
                    <RouterButtonLink to="/domains" search={{ traffic: domain }} size="sm" variant="ghost">
                      {entry.cleanupNeeded ? t`Review deletion` : t`Review`}
                    </RouterButtonLink>
                  )
                }
              >
                {ip ? t`${ip} may still be billed at DigitalOcean.` : t`DigitalOcean hasn't confirmed deletion.`}
              </Callout>
            );
          return (
            <Callout
              key={u.receipt}
              tone="warning"
              title={t`Review the reserved IP create for ${domain}`}
              actions={
                u.failure ? (
                  <Button size="sm" variant="ghost" onClick={refresh}>
                    <Trans>Check again</Trans>
                  </Button>
                ) : (
                  <Button size="sm" variant="ghost" onClick={() => setResolving(u)}>
                    <Trans>Review</Trans>
                  </Button>
                )
              }
            >
              {u.failure
                ? t`DigitalOcean couldn't be read. Check the account before reviewing.`
                : t`An unassigned address can still be billed.`}
            </Callout>
          );
        }
        if (u.deleting.length > 0) {
          const list = u.deleting.join(", ");
          if (held)
            return (
              <Callout
                key={u.receipt}
                tone="warning"
                title={t`Deleting ${name}'s servers at ${title} is paused after the restore`}
                actions={
                  <Link to="/settings/integrations" hash={PROVIDER_HOLD} className="dw-btn dw-btn-ghost dw-btn-sm">
                    <Trans>Resume provider work</Trans>
                  </Link>
                }
              >
                {u.failure || t`Deleting ${list} at ${title}.`}
              </Callout>
            );
          return (
            <Callout key={u.receipt} tone="warning" title={t`${title} hasn't confirmed deleting ${name}'s servers`}>
              {u.failure || t`Deleting ${list} at ${title}.`}
            </Callout>
          );
        }
        return (
          <Callout
            key={u.receipt}
            tone="warning"
            title={t`${title} didn't say whether it created ${name}`}
            actions={
              <Button size="sm" variant="ghost" onClick={() => setResolving(u)}>
                <Trans>Review</Trans>
              </Button>
            }
          >
            {t`A server it made is billed until it's deleted.`}
          </Callout>
        );
      })}
      {left.map((s) => (
        <LeftBehind key={s.name} server={s} title={title} refresh={refresh} />
      ))}
      {retired.map((s) => {
        const name = s.name;
        return (
          <Callout
            key={s.name}
            tone="warning"
            title={t`${name} was retired at ${title}`}
            actions={
              CONSOLES[provider] && (
                <a href={CONSOLES[provider]} target="_blank" rel="noreferrer" className="dw-btn dw-btn-ghost dw-btn-sm">
                  <Icon name="external" size={14} />
                  <span>{t`Check at ${title}`}</span>
                </a>
              )
            }
          >
            {t`It may still exist at ${title} and be billed. Delete it there if you don't want it.`}
          </Callout>
        );
      })}
      {kept.map((s) => (
        <LeftBehind key={s.name} server={s} title={title} refresh={refresh} kept />
      ))}
      {resolving && (
        <ResolveSheet
          create={resolving}
          title={title}
          close={() => setResolving(undefined)}
          refresh={refresh}
          provider={provider}
        />
      )}
    </>
  );
}

function LeftBehind({
  server,
  title,
  refresh,
  kept = false,
}: {
  server: CloudServer;
  title: string;
  refresh: () => void;
  kept?: boolean;
}) {
  const { t } = useLingui();
  const changes = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const { name, hourly, monthly } = server;
  return (
    <Callout
      tone={kept ? "info" : "warning"}
      title={kept ? t`${name} is kept at ${title}` : t`${name} is still at ${title}`}
      actions={
        <Button
          size="sm"
          variant="ghost"
          onClick={() =>
            sheet.open({ kind: "plan", make: () => changes.planDeleteCloudServer({ name }), onClose: refresh })
          }
        >
          {kept ? t`Delete at ${title}` : t`Review deletion`}
        </Button>
      }
    >
      {hourly
        ? t`Billed by ${title} while it exists: ${hourly} an hour.`
        : monthly
          ? t`Billed by ${title} while it exists: ${monthly} a month.`
          : t`Billed by ${title} while it exists.`}
    </Callout>
  );
}

/** Picks which of a lost create's candidates to delete, none to only close it, for a reviewed plan. */
function ResolveSheet({
  create,
  title,
  provider,
  close,
  refresh,
}: {
  create: UnresolvedCloudCreate;
  title: string;
  provider: string;
  close: () => void;
  refresh: () => void;
}) {
  const { t, i18n } = useLingui();
  const changes = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const [chosen, setChosen] = useState<string[]>([]);
  const name = create.name;
  const plan = () => {
    close();
    sheet.open({
      kind: "plan",
      make: () =>
        changes.planResolveCloudCreate({
          provider,
          receipt: create.receipt,
          deleteIds: chosen,
        }),
      onClose: refresh,
    });
  };
  const attempts = create.joinAttempts.join(", ");
  return (
    <Sheet
      open
      title={t`Resolve ${name}'s create`}
      onClose={close}
      className="app-sheet"
      footer={
        <>
          <Button variant="ghost" onClick={close}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" onClick={plan}>
            {chosen.length ? <Trans>Review deletion</Trans> : <Trans>Review closing it</Trans>}
          </Button>
        </>
      }
    >
      <fieldset className="cloud-fields">
        <legend className="dw-field-label">
          {create.domain ? t`Reserved IPs at DigitalOcean` : t`Servers with its tag at ${title}`}
        </legend>
        {create.candidates.length === 0 && <p className="dw-text-caption">{t`None found yet.`}</p>}
        {create.candidates.map((c) => {
          const id = c.id;
          const made = c.createdAt
            ? i18n.date(new Date(Number(c.createdAt.seconds) * 1000), { dateStyle: "medium", timeStyle: "short" })
            : "";
          const checked = chosen.includes(c.id);
          return (
            <label key={c.id} className={cx("app-front-choice", checked && "is-on")}>
              <input
                type="checkbox"
                checked={checked}
                onChange={(e) =>
                  setChosen((ids) => (e.target.checked ? [...ids, c.id] : ids.filter((other) => other !== c.id)))
                }
              />
              <span className="app-front-name">
                {create.domain ? (c.holder ? t`${id} on ${c.holder}` : t`${id} · Unassigned`) : t`ID ${id}`}
                {made ? ` · ${made}` : ""}
                {!create.domain && c.ipv4 ? ` · ${c.ipv4}` : ""}
              </span>
            </label>
          );
        })}
        {attempts && <p className="dw-text-caption">{t`Tried to join from ${attempts}`}</p>}
      </fieldset>
    </Sheet>
  );
}
