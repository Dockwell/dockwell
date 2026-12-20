// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type CloudServer, ServerService, type UnresolvedCloudCreate } from "@dockwell/api";
import { Button, Callout, Sheet } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { providerTitle, useCloudAccounts, useCloudReview } from "./ProvisionServer";

/**
 * What needs review at a provider other than Hetzner (ADR 0146): for an admin,
 * each create whose answer was lost, with Review, and each server left behind,
 * with Review deletion and what it costs; for anyone else, a count.
 */
export function CloudReviewRows({ provider, inFleet }: { provider: string; inFleet: (serverId: string) => boolean }) {
  const { t } = useLingui();
  const accounts = useCloudAccounts();
  const summary = accounts.data?.providers.find((p) => p.provider === provider);
  const admin = useMay()(ServerService.method.listCloudReview, { install: true }).allowed;
  const review = useCloudReview(provider, admin && !!summary && (summary.connected || summary.needsReview > 0));
  const title = providerTitle(provider);
  const [resolving, setResolving] = useState<UnresolvedCloudCreate | undefined>();
  if (!summary || summary.needsReview === 0) return null;
  const refresh = () => {
    void accounts.refetch();
    void review.refetch();
  };
  if (!admin) {
    const count = summary.needsReview;
    return <Callout tone="warning" title={t`Needs an admin's review`}>{t`${count} at ${title}`}</Callout>;
  }
  const left = (review.data?.servers ?? []).filter((s) => s.cleanupNeeded || (s.serverId && !inFleet(s.serverId)));
  return (
    <>
      {(review.data?.unresolved ?? []).map((u) => {
        const name = u.name;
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

function LeftBehind({ server, title, refresh }: { server: CloudServer; title: string; refresh: () => void }) {
  const { t } = useLingui();
  const changes = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const { name, hourly, monthly } = server;
  return (
    <Callout
      tone="warning"
      title={t`${name} is still at ${title}`}
      actions={
        <Button
          size="sm"
          variant="ghost"
          onClick={() =>
            sheet.open({ kind: "plan", make: () => changes.planDeleteCloudServer({ name }), onClose: refresh })
          }
        >
          <Trans>Review deletion</Trans>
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
      make: () => changes.planResolveCloudCreate({ provider, receipt: create.receipt, deleteIds: chosen }),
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
        <Button variant="primary" onClick={plan}>
          {chosen.length ? <Trans>Review deletion</Trans> : <Trans>Review closing it</Trans>}
        </Button>
      }
    >
      <fieldset className="cloud-fields">
        <legend className="dw-field-label">{t`Servers with its tag at ${title}`}</legend>
        {create.candidates.length === 0 && <p className="dw-text-caption">{t`None found yet.`}</p>}
        {create.candidates.map((c) => {
          const id = c.id;
          const made = c.createdAt
            ? i18n.date(new Date(Number(c.createdAt.seconds) * 1000), { dateStyle: "medium", timeStyle: "short" })
            : "";
          return (
            <label key={c.id} className="app-front-choice">
              <input
                type="checkbox"
                checked={chosen.includes(c.id)}
                onChange={(e) =>
                  setChosen((ids) => (e.target.checked ? [...ids, c.id] : ids.filter((other) => other !== c.id)))
                }
              />
              <span>
                {t`ID ${id}`}
                {made ? ` · ${made}` : ""}
                {c.ipv4 ? ` · ${c.ipv4}` : ""}
              </span>
            </label>
          );
        })}
        {attempts && <p className="dw-text-caption">{t`Tried to join from ${attempts}`}</p>}
      </fieldset>
    </Sheet>
  );
}
