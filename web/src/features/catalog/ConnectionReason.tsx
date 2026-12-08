// SPDX-License-Identifier: AGPL-3.0-only

import { CatalogConnectionBlock } from "@dockwell/api";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

/** Panel words shared by the install picker and an installed app's mail options. */
export function useConnectionBlockWords(app: string) {
  const { t } = useLingui();
  return (block: CatalogConnectionBlock) => {
    switch (block) {
      case CatalogConnectionBlock.NOT_SHARED:
        return t`Serves another app and isn't shared`;
      case CatalogConnectionBlock.APP_NEEDS_BUCKET_ROOT:
        return t`This bucket already serves another app, and ${app} needs the whole bucket`;
      case CatalogConnectionBlock.BUCKET_PREFIX_NOT_ISOLATED:
        return t`Another app's files aren't isolated by a prefix, so they could mix with ${app}'s`;
      case CatalogConnectionBlock.STORAGE_URL_UNSUPPORTED:
        return t`${app} needs a single storage URL, which saved connections can't supply yet`;
      case CatalogConnectionBlock.SMTP_STARTTLS_UNSUPPORTED:
        return t`Uses STARTTLS, which ${app} can't be told to require`;
      case CatalogConnectionBlock.SMTP_IMPLICIT_TLS_UNSUPPORTED:
        return t`Uses TLS from the start, but ${app} can't be told to use that mode`;
      case CatalogConnectionBlock.SMTP_PLAINTEXT_UNSUPPORTED:
        return t`Uses unencrypted SMTP, but ${app} can't be told to go without TLS`;
      default:
        return undefined;
    }
  };
}

/** A reason the control plane words to follow a colon, as a sentence of its own. */
function capital(why: string): string {
  return why.charAt(0).toUpperCase() + why.slice(1);
}

/** A reason's first clause, which fits a line, as "It serves another app already". */
function firstClause(why: string): string {
  // A ", which" clause says why, so it stays (slice 2 re-check, N5).
  return why.match(/^(.*?)(?:, and |, so |\. )/)?.[1] ?? why.replace(/\.$/, "");
}

/**
 * Why a way can't be taken: a short line, with the original reason behind Why
 * (slice 2 review, L3). Legacy server reasons have no localized short clause.
 */
export function Reason({ why, fromServer = false }: { why: string; fromServer?: boolean }) {
  const [open, setOpen] = useState(false);
  const { t, i18n } = useLingui();
  const showTranslatedLead = fromServer && i18n.locale !== "en";
  const full = capital(why);
  const short = showTranslatedLead ? t`This connection can't meet the app's needs` : firstClause(full);
  if (short === full) return <>{full}</>;
  return (
    <>
      {open && showTranslatedLead ? <span lang="en">{full}</span> : open ? full : short}{" "}
      <button
        type="button"
        className="catalog-change"
        aria-expanded={open}
        onClick={(event) => {
          event.preventDefault();
          setOpen(!open);
        }}
      >
        {open ? <Trans context="show less of the rest">Less</Trans> : <Trans>Why</Trans>}
      </button>
    </>
  );
}
