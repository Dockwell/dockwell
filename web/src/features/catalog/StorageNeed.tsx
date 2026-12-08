// SPDX-License-Identifier: AGPL-3.0-only

import {
  CatalogConnectionBlock,
  type CatalogNeedOption,
  ChangeService,
  type ConnectionInfo,
  Feature,
  Kind,
  type Need,
  Part,
} from "@dockwell/api";
import { BrandMark, Button, Icon } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useId } from "react";

import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { ConnectionMark, MailMark, StorageMark } from "../connections/ProviderMark";
import { useConnections } from "../connections/useConnections";
import { Reason, useConnectionBlockWords } from "./ConnectionReason";
import { NeedOptionCard } from "./NeedOptionCard";
import { unavailable } from "./needs";

/** The choice that leaves an optional need unmet, as the control plane names it. */
export const UNSET = "unset";

/** Whether a need is for storage, which a connection meets (ADR 0099). */
export function isStorage(need: Need): boolean {
  return need.kind === Kind.S3;
}

/** Whether a need is for a mail server, which a connection meets (ADR 0099). */
export function isMail(need: Need): boolean {
  return need.kind === Kind.SMTP;
}

/** Whether a connection meets a need: storage's or a mail server's. */
export function isConnected(need: Need): boolean {
  return isStorage(need) || isMail(need);
}

/** What a need asks of a bucket, each once, such as signed URLs. */
export function needFeatures(need: Need): Feature[] {
  return [...new Set(need.accepts.flatMap((a) => a.features))].sort((a, b) => a - b);
}

/** Whether an install admin is the one asking, who adds a connection and links one. */
export function useMayLink() {
  return useMay()(ChangeService.method.proposeChange, { install: true });
}

/** What a need asks of a bucket, in a line, such as "Needs signed URLs". */
export function useFeatureLine(need: Need): string {
  const { t } = useLingui();
  const words: Partial<Record<Feature, string>> = {
    [Feature.PRESIGNED_URLS]: t`signed URLs`,
    [Feature.VIRTUAL_HOST]: t`the bucket in the host name`,
    [Feature.PATH_STYLE]: t`the bucket in the path`,
    [Feature.MULTIPART]: t`uploads in parts`,
    [Feature.BATCH_DELETE]: t`deleting many objects at once`,
    [Feature.CORS]: t`uploads straight from browsers`,
    [Feature.PUBLIC_READ]: t`reading objects at its public address`,
    [Feature.OBJECT_ACL]: t`an ACL on each object`,
    [Feature.PRESIGNED_POST]: t`form uploads from browsers`,
    [Feature.SDK_CHECKSUMS]: t`the checksums AWS's SDKs send`,
  };
  const named = needFeatures(need)
    .map((f) => words[f])
    .filter((w): w is string => !!w);
  if (named.length === 0) return t`Any S3-compatible bucket`;
  const list = named.join(", ");
  return t`Needs ${list}`;
}

/**
 * A storage or mail need on the install sheet (ADR 0099): what meets it in a line,
 * with Change, or, while changing or with nothing picked, its ways, each a card to
 * pick: the app's own disk, or no mail, where the need is optional, and each
 * connection the new project may use, one that can't meet it off with why. An install
 * admin adds a connection from here, which then meets it.
 */
export function StorageNeed({
  need,
  app,
  options,
  value,
  picking,
  disabled,
  onChange,
  onPick,
  onAdd,
  onShare,
}: {
  need: Need;
  app: string;
  options: readonly CatalogNeedOption[];
  /** The choice picked, "" where none can be. */
  value: string;
  /** Its ways are open, as Change opened them. */
  picking: boolean;
  disabled?: boolean;
  onChange: () => void;
  onPick: (choice: string) => void;
  /** Opens the sheet that adds a connection, whose name then meets the need. */
  onAdd: () => void;
  onShare: (connection: ConnectionInfo) => void;
}) {
  const { t } = useLingui();
  const blockWords = useConnectionBlockWords(app);
  const id = useId();
  const may = useMayLink();
  const mail = isMail(need);
  const features = useFeatureLine(need);
  const takes = mail ? t`Any mail server` : features;
  const unsetWords = mail ? t`Not set` : t`On its own disk`;
  const own = options.find((o) => o.choice === UNSET);
  const connections = options.filter((o) => o.connection !== "");
  // Each connection's provider, for its mark: the list names connections only.
  const { data: savedConnections } = useConnections();
  const saved = savedConnections?.connections ?? [];
  const markOf = (name: string, size?: number) => {
    const c = saved.find((x) => x.name === name);
    if (c) return <ConnectionMark connection={c} size={size} />;
    return mail ? <MailMark size={size} /> : <StorageMark size={size} />;
  };
  const ownMark = (size?: number) => <BrandMark icon={mail ? "minus" : "server"} size={size} />;
  const usable = connections.filter((o) => !unavailable(o));
  const picked = options.find((o) => o.choice === value && !unavailable(o));
  const canAdd = may.allowed && (mail || !need.sets.some((set) => set.part === Part.URL));
  const add = canAdd ? (
    <Button
      size="sm"
      variant={usable.length === 0 ? "secondary" : "ghost"}
      icon="plus"
      onClick={onAdd}
      disabled={disabled}
    >
      {mail ? <Trans>Add a mail server</Trans> : <Trans>Add a connection</Trans>}
    </Button>
  ) : null;
  // Nothing meets it, and the app can't go without it: that, in a line, with the way
  // to add one beside it, never an empty card (#792).
  if (!picking && !picked && connections.length === 0 && !own) {
    return (
      <fieldset className="catalog-chosen is-warning" aria-labelledby={id}>
        <span id={id} className="catalog-chosen-label">
          {need.label}
        </span>
        <span className="catalog-chosen-value">
          <Icon name="shield" size={14} className="catalog-chosen-icon" />
          <span>
            {mail ? <Trans>No mail server yet, and {app} needs one</Trans> : <Trans>No connection meets it yet</Trans>}
          </span>
          {add}
        </span>
      </fieldset>
    );
  }

  if (!picking && picked) {
    const label = picked.connectionLabel || picked.connection;
    const what = need.label.toLowerCase();
    const canChange = (own ? 1 : 0) + connections.length > 1 || canAdd;
    return (
      <fieldset className="catalog-chosen" aria-labelledby={id}>
        <span id={id} className="catalog-chosen-label">
          {need.label}
        </span>
        <span className="catalog-chosen-value">
          {picked.choice === UNSET ? ownMark(24) : markOf(picked.connection, 24)}
          <span>{picked.choice === UNSET ? unsetWords : label}</span>
          {canChange ? (
            picked.choice === UNSET ? (
              <button type="button" className="catalog-change" onClick={onChange}>
                {mail ? <Trans>Set up</Trans> : <Trans>Use a connection</Trans>}
              </button>
            ) : (
              <button type="button" className="catalog-change" aria-label={t`Change ${what}`} onClick={onChange}>
                <Trans>Change</Trans>
              </button>
            )
          ) : null}
        </span>
      </fieldset>
    );
  }
  return (
    <fieldset className="catalog-engines catalog-need" aria-labelledby={id} disabled={disabled}>
      <span id={id} className="catalog-chosen-label">
        {need.label}
      </span>
      <div className="catalog-need-ways">
        <span className="catalog-need-takes">{takes}</span>
        {own ? (
          <NeedOptionCard
            group={id}
            choice={UNSET}
            selected={value === UNSET}
            off={false}
            name={unsetWords}
            mark={ownMark(20)}
            state={mail ? <Trans>{app} sends no mail</Trans> : <Trans>{app} keeps its files beside it</Trans>}
            onPick={onPick}
          />
        ) : null}
        {connections.map((o) => {
          const off = unavailable(o);
          const reason = blockWords(o.connectionBlock);
          const standalone = o.connectionBlock === CatalogConnectionBlock.NOT_SHARED;
          const connection = standalone ? saved.find((c) => c.name === o.connection) : undefined;
          return (
            <NeedOptionCard
              key={o.choice}
              group={id}
              choice={o.choice}
              selected={o.choice === value}
              off={off}
              name={o.connectionLabel || o.connection}
              detail={o.connectionLabel && o.connectionLabel !== o.connection ? o.connection : undefined}
              mark={markOf(o.connection, 20)}
              state={
                off ? (
                  (reason ??
                  (o.why ? <Reason why={o.why} fromServer /> : t`This connection can't meet the app's needs`))
                ) : mail ? (
                  <MailState option={o} app={app} />
                ) : o.connectionShared ? (
                  t`Shared with other apps, each under its own prefix`
                ) : (
                  t`Checked from ${app}'s server before it's planned`
                )
              }
              onPick={onPick}
            >
              {standalone && savedConnections ? (
                may.allowed && connection && (connection.host || connection.endpoint) ? (
                  <Button
                    className="catalog-need-action"
                    size="sm"
                    variant="secondary"
                    disabled={disabled}
                    onClick={() => onShare(connection)}
                  >
                    <Trans>Share it</Trans>
                  </Button>
                ) : (
                  <RouterButtonLink
                    className="catalog-need-action"
                    to="/connections/$name"
                    params={{ name: o.connection }}
                    size="sm"
                    disabled={disabled}
                  >
                    <Trans>Open connection</Trans>
                  </RouterButtonLink>
                )
              ) : null}
            </NeedOptionCard>
          );
        })}
        {usable.length === 0 && !own ? (
          <span className="catalog-need-server is-off">
            <Icon name="shield" size={14} className="catalog-chosen-icon" />
            <span className="catalog-need-server-state">
              <Trans>No connection meets it yet</Trans>
            </span>
          </span>
        ) : null}
        {add ? <span>{add}</span> : null}
      </div>
    </fieldset>
  );
}

/** A mail server's way, as a line: who the app's mail comes from, and whether it's shared. */
function MailState({ option, app }: { option: CatalogNeedOption; app: string }) {
  const { t } = useLingui();
  const sender = option.connectionSender;
  const shared = option.connectionShared
    ? ` · ${t({ message: "shared", context: "a connection more than one app may use" })}`
    : "";
  return (
    <>
      {sender ? `${t`Sends as ${sender}`}${shared}` : `${t`Checked from ${app}'s server before it's planned`}${shared}`}
    </>
  );
}
