// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { type CloudflareCheck, CloudflareName, RouteWay, type WayOption } from "@dockwell/api";
import { cx, Glyph, SelectField, STATUS, type Status, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { type ReactNode, type Ref, useId } from "react";

import { formatClock } from "../../lib/format";
import { isGuardedKind, providerCardName, providerDisplayName } from "../dns/dns";
import { nextName, oneLabel, type TakeOverInit, wayOf, type Zone } from "./publish";

import "./DomainStep.css";

/** A state under the field it's about: its shape and colour, a fact, and one action at most. */
export function StateLine({ status, children, action }: { status: Status; children: ReactNode; action?: ReactNode }) {
  return (
    <span className="domain-step-state">
      <span className={cx("domain-step-glyph", `dw-tone-${STATUS[status].tone}`)}>
        <Glyph shape={STATUS[status].shape} size={8} />
      </span>
      <span>
        {children}
        {action ? <> · {action}</> : null}
      </span>
    </span>
  );
}

/** An action in a state line: a link-like button that does it here. */
function Act({ onClick, children, className }: { onClick: () => void; children: ReactNode; className?: string }) {
  return (
    <button type="button" className={cx("domain-step-act", className)} onClick={onClick}>
      {children}
    </button>
  );
}

/** A connected zone whose provider can't publish for this project yet. */
export function ProviderReach({
  admin,
  provider,
  providerKind,
  onUse,
}: {
  admin: boolean;
  provider?: string;
  providerKind?: string;
  onUse?: () => void;
}) {
  const { t } = useLingui();
  const displayName = providerDisplayName(providerKind);
  return (
    <StateLine
      status="degraded"
      action={admin && provider && onUse ? <Act onClick={onUse}>{t`Use ${provider} here`}</Act> : undefined}
    >
      {admin
        ? t`${displayName} doesn't serve this project`
        : t`${displayName} doesn't serve this project. An admin can give it access`}
    </StateLine>
  );
}

/**
 * The name, as a subdomain and a zone a connected DNS provider writes in (ADR 0104,
 * section 1): `wiki` and `.example.com`, or a whole name typed under Another domain.
 */
export function DomainName({
  label,
  sub,
  onSub,
  zone,
  onZone,
  zones,
  error,
  readOnly,
  field,
  children,
}: {
  /** Field heading, defaulting to Domain. */
  label?: string;
  sub: string;
  onSub: (value: string) => void;
  /** The zone picked, or "" for another domain. */
  zone: string;
  onZone: (zone: string) => void;
  zones: readonly Zone[];
  error?: string;
  readOnly?: boolean;
  field?: Ref<HTMLInputElement>;
  /** The state under the field. */
  children?: ReactNode;
}) {
  const { t } = useLingui();
  const labelId = useId();
  const fieldLabel = label ?? t`Domain`;
  return (
    <div className="domain-step-name">
      <span className="dw-field-label" id={labelId}>
        {fieldLabel}
      </span>
      <div className="domain-step-row">
        <TextField
          ref={field}
          className="domain-step-sub"
          aria-label={zone ? t`Subdomain` : fieldLabel}
          aria-describedby={labelId}
          mono
          autoCapitalize="none"
          autoCorrect="off"
          spellCheck={false}
          placeholder={zone ? "" : "shop.example.net"}
          value={sub}
          readOnly={readOnly}
          error={error}
          onChange={(event) => onSub(event.target.value)}
        />
        <SelectField
          className="domain-step-zone"
          aria-label={t`Zone`}
          mono
          value={zone}
          disabled={readOnly}
          options={[
            ...zones.map((z) => ({ value: z.zone, label: `.${z.zone}`, name: true })),
            { value: "", label: t({ message: "Another domain", context: "a domain in no connected zone" }) },
          ]}
          onChange={(event) => onZone(event.target.value)}
        />
      </div>
      {children}
    </div>
  );
}

/**
 * What a connected zone says of a name, as a state and its one action (ADR 0104, section
 * 1 and the States mock): free, taken with a free name beside it, past Cloudflare's free
 * certificate with one that's under it, or made in Cloudflare and pointing here.
 */
function RecordState({
  check,
  checking,
  domain,
  sub,
  companion,
  companionOn = true,
  onCompanion,
  takesOver,
  onTakesOver,
  onSub,
  providerKind,
  onPickProvider,
}: {
  check: CloudflareCheck | undefined;
  checking: boolean;
  domain: string;
  sub: string;
  zone: string;
  companion: string;
  /** Whether the name's other half, www or the bare domain, answers beside it. */
  companionOn?: boolean;
  /** Opens the choice to leave the other half out, one step away. */
  onCompanion?: () => void;
  takesOver: readonly TakeOverInit[];
  onTakesOver: (next: TakeOverInit[]) => void;
  onSub: (value: string) => void;
  providerKind?: string;
  /** Called when two connected providers hold the same zone and the user picks one. */
  onPickProvider?: (providerName: string) => void;
}) {
  const { t, i18n } = useLingui();
  const providerName = providerDisplayName(check?.providerKind || providerKind);
  if (!check) {
    return checking && domain !== "" ? (
      <StateLine status="deploying">{t`Checking Dockwell and ${providerName}`}</StateLine>
    ) : null;
  }
  const consented = check.recordId !== "" && takesOver.some((o) => o.recordId === check.recordId);
  const record = check.record;
  switch (check.state) {
    case CloudflareName.AMBIGUOUS_PROVIDER: {
      const names = check.providers.map((p) => providerCardName(p.provider)).join(", ");
      return (
        <div className="domain-step-ambiguous">
          <StateLine status="degraded">
            {t`More than one DNS provider holds ${check.zone} (${names}). Pick which to use`}
          </StateLine>
          {onPickProvider ? (
            <fieldset className="domain-step-provider-picks" aria-label={t`DNS provider`}>
              {check.providers.map((p) => (
                <Act key={p.name} className="domain-step-provider-pick" onClick={() => onPickProvider(p.name)}>
                  <span>{t`Use ${providerCardName(p.provider)}`}</span>{" "}
                  <span className="domain-step-provider-name">({p.name})</span>
                </Act>
              ))}
            </fieldset>
          ) : null}
        </div>
      );
    }
    case CloudflareName.FREE:
      return (
        <StateLine
          status="healthy"
          action={companion && onCompanion ? <Act onClick={onCompanion}>{t`Change`}</Act> : undefined}
        >
          {companion
            ? companionOn
              ? t`${domain}, with ${companion} beside it`
              : t`${domain} alone, without ${companion}`
            : t`Free in Dockwell and at ${providerName}`}
        </StateLine>
      );
    case CloudflareName.OURS:
      return (
        <StateLine status="healthy">
          <Trans>Published already</Trans>
        </StateLine>
      );
    case CloudflareName.TAKEN: {
      if ((check.providerKind || providerKind) === "rfc2136") {
        return (
          <StateLine status="down">{t`Dockwell didn't make the record at ${domain}. It can't publish there. Remove the record at the primary, then check again.`}</StateLine>
        );
      }
      if (isGuardedKind(check.providerKind || providerKind)) {
        return (
          <StateLine status="down">{t`Dockwell didn't make the record at ${domain}. It can't publish there. Remove the record at ${providerName}, then check again.`}</StateLine>
        );
      }
      if (check.recordId === "") {
        const next = nextName(sub || "www");
        return (
          <StateLine status="down" action={<Act onClick={() => onSub(next)}>{t`Use ${next}`}</Act>}>
            {t`Taken at ${providerName}`}
          </StateLine>
        );
      }
      return consented ? (
        <StateLine
          status="degraded"
          action={<Act onClick={() => onTakesOver(takesOver.filter((o) => !o.recordId))}>{t`Keep it`}</Act>}
        >
          {t`Replaces ${record}, made in ${providerName}. Undo puts it back`}
        </StateLine>
      ) : (
        <StateLine
          status="degraded"
          action={
            <Act
              onClick={() => onTakesOver([...takesOver.filter((o) => !o.recordId), { recordId: check.recordId }])}
            >{t`Replace it`}</Act>
          }
        >
          {t`A record exists: ${record}, made in ${providerName}`}
        </StateLine>
      );
    }
    case CloudflareName.TAKE_ON:
      if (check.recordId === "") {
        return (
          <StateLine status="degraded">
            {t`Made in ${providerName} and pointing here. An admin can take it on`}
          </StateLine>
        );
      }
      return consented ? (
        <StateLine
          status="healthy"
          action={<Act onClick={() => onTakesOver(takesOver.filter((o) => !o.recordId))}>{t`Leave it`}</Act>}
        >
          {t`Takes on ${record}, made in ${providerName}`}
        </StateLine>
      ) : (
        <StateLine
          status="degraded"
          action={
            <Act
              onClick={() => onTakesOver([...takesOver.filter((o) => !o.recordId), { recordId: check.recordId }])}
            >{t`Take it on`}</Act>
          }
        >
          {t`Made in ${providerName} and pointing here: ${record}`}
        </StateLine>
      );
    case CloudflareName.PAST_CERTIFICATE: {
      const under = oneLabel(sub);
      return (
        <StateLine status="down" action={<Act onClick={() => onSub(under)}>{t`Use ${under}`}</Act>}>
          {t`${domain} is past Cloudflare's free certificate`}
        </StateLine>
      );
    }
    case CloudflareName.WAITING: {
      const at = check.checksAgain ? formatClock(timestampDate(check.checksAgain), i18n.locale) : "";
      return (
        <StateLine status="unknown">
          {at
            ? t`${providerName} asked Dockwell to wait. It checks again at ${at}`
            : t`${providerName} asked Dockwell to wait`}
        </StateLine>
      );
    }
  }
  return null;
}

/**
 * What a connected zone says of a name, as a state and its one action (ADR 0104, section
 * 1 and the States mock): its record, then the tunnel's rule made by hand that serves
 * it, for an admin to take on or move to Dockwell. A check that couldn't be made says
 * so, with Check again, rather than nothing (the review's B-M1).
 */
export function NameState(
  props: Parameters<typeof RecordState>[0] & {
    /** Why the check couldn't be made, or "". */
    failed: string;
    onAgain: () => void;
    /** Already served in Dockwell, shown instead of saying the name is free. */
    usedBy?: { label: string; onLeave: () => void };
  },
) {
  const { t } = useLingui();
  const { check, failed, onAgain, takesOver, onTakesOver, usedBy } = props;
  if (usedBy) {
    return (
      <StateLine
        status="down"
        action={
          <Link className="domain-step-act" to="/domains" search={{ q: props.domain }} onClick={usedBy.onLeave}>
            <Trans>Open it</Trans>
          </Link>
        }
      >
        {t`Used by ${usedBy.label}`}
      </StateLine>
    );
  }
  if (failed) {
    return (
      <StateLine status="degraded" action={<Act onClick={onAgain}>{t`Check again`}</Act>}>
        {failed}
      </StateLine>
    );
  }
  const hand = check?.handRule;
  const ruleConsented =
    hand !== undefined && takesOver.some((o) => o.hostname === hand.hostname && o.tunnel === hand.tunnel);
  const rule = hand
    ? { tunnel: hand.tunnel, hostname: hand.hostname, ...(hand.path ? { path: hand.path } : {}) }
    : undefined;
  const withoutRule = () => takesOver.filter((o) => !o.hostname);
  const tunnelName = hand?.tunnelName ?? "";
  const service = hand?.service ?? "";
  return (
    <>
      <RecordState {...props} />
      {hand && rule ? (
        ruleConsented ? (
          <StateLine status="healthy" action={<Act onClick={() => onTakesOver(withoutRule())}>{t`Leave it`}</Act>}>
            {hand.reachesProxy
              ? t`Takes on the rule made in Cloudflare in ${tunnelName}. Undo puts it back`
              : t`Moves the rule made in Cloudflare in ${tunnelName} to the server's proxy. Undo puts it back`}
          </StateLine>
        ) : (
          <StateLine
            status="degraded"
            action={
              <Act onClick={() => onTakesOver([...withoutRule(), rule])}>
                {hand.reachesProxy ? t`Take it on` : t`Move it to Dockwell`}
              </Act>
            }
          >
            {hand.reachesProxy
              ? t`A rule made in Cloudflare in ${tunnelName} sends it to the server's proxy`
              : t`A rule made in Cloudflare in ${tunnelName} sends it to ${service}`}
          </StateLine>
        )
      ) : null}
    </>
  );
}

/** What each way is called, and what it does, in a line each. */
function useWayWords(server: string, address: string, providerName: string) {
  const { t } = useLingui();
  // A record points at the server's address, where it's known (the review's B-L4).
  const at = address || server;
  return {
    name: (w: WayOption | undefined, way: RouteWay): string => {
      const tunnel = w?.tunnelName || w?.tunnel || "";
      switch (way) {
        case RouteWay.SERVER_TUNNEL:
          return !tunnel || tunnel.toLowerCase() === server.toLowerCase()
            ? t`Through ${server}'s Cloudflare tunnel`
            : t`Through the tunnel ${tunnel} on ${server}`;
        case RouteWay.OWN_TUNNEL:
          return t`Dockwell's own tunnel on ${server}`;
        case RouteWay.PROXY:
          return t`Through Cloudflare's proxy`;
        case RouteWay.OWN_HTTPS:
          return t`This server's own HTTPS`;
        case RouteWay.FRONT:
          return t`Something else in front`;
      }
      return t`None yet`;
    },
    does: (w: WayOption | undefined, way: RouteWay, flexible: boolean): string => {
      // The server is named once, in the way's own line (the polish round).
      const reaches = w?.reaches ?? "";
      switch (way) {
        case RouteWay.SERVER_TUNNEL:
          return reaches
            ? t`Cloudflare ends HTTPS, and the tunnel reaches the server at ${reaches}`
            : t`Cloudflare ends HTTPS, and the tunnel reaches the server's proxy`;
        case RouteWay.OWN_TUNNEL:
          return t`A tunnel only Dockwell writes, about 20 MB on the server`;
        case RouteWay.PROXY:
          return flexible
            ? t`A proxied record to ${at}, which Cloudflare reaches over HTTP`
            : t`A proxied record to ${at}, and a certificate by DNS`;
        case RouteWay.OWN_HTTPS:
          return t`A DNS-only record to ${at}, which gets its own certificate`;
        case RouteWay.FRONT:
          return t`Dockwell writes nothing at ${providerName}. What's in front ends HTTPS`;
      }
      return "";
    },
  };
}

/** Localizes well-known control-plane words for a disabled way in. */
function useWayOffWords() {
  const { t } = useLingui();
  return {
    off: (raw: string): string => {
      if (raw === "The token lacks Cloudflare Tunnel edit") return t`The token lacks Cloudflare Tunnel edit`;
      return raw;
    },
    action: (raw: string): string => {
      if (raw === "Add it to this token") return t`Add it to this token`;
      if (raw === "Add a tunnel") return t`Add a tunnel`;
      return raw;
    },
  };
}

/** What fixes a way that's off: a page at Cloudflare (with Check again), or the catalog's tunnel. */
function OffAction({ option, onLeave, onAgain }: { option: WayOption; onLeave: () => void; onAgain?: () => void }) {
  const { t } = useLingui();
  const offWords = useWayOffWords();
  if (option.action === "") return null;
  const label = offWords.action(option.action);
  if (option.actionUrl !== "") {
    return (
      <>
        <a className="domain-step-act" href={option.actionUrl} target="_blank" rel="noreferrer">
          {label}
        </a>
        {onAgain ? (
          <>
            {" · "}
            <Act onClick={onAgain}>{t`Check again`}</Act>
          </>
        ) : null}
      </>
    );
  }
  if (option.way === RouteWay.OWN_TUNNEL) {
    return (
      <Link className="domain-step-act" to="/catalog/$entryId" params={{ entryId: "cloudflared" }} onClick={onLeave}>
        {label}
      </Link>
    );
  }
  return null;
}

/** The ways a person can pick, each once: the server's tunnels, then the rest in the check's order. */
function choices(check: CloudflareCheck): WayOption[] {
  return check.ways.filter((w, i) => check.ways.findIndex((o) => o.way === w.way && o.tunnel === w.tunnel) === i);
}

/**
 * How the name is reached, decided for the person in one line with Change beside it
 * (ADR 0104, section 2): the check's default, why it isn't the first where it isn't,
 * and, under Change, every way as a card, one that can't be taken saying why with what
 * fixes it.
 */
export function WayIn({
  check,
  way,
  tunnel,
  onWay,
  open,
  onOpen,
  server,
  address = "",
  admin,
  onStrict,
  onLeave,
  onAgain,
}: {
  check: CloudflareCheck | undefined;
  way: RouteWay;
  tunnel: string;
  onWay: (way: RouteWay, tunnel: string) => void;
  /** Whether the ways show as cards. */
  open: boolean;
  onOpen: (open: boolean) => void;
  /** The server's name. */
  server: string;
  /** The server's public address, where it's known. */
  address?: string;
  /** Whether the caller may set the zone to Full (strict). */
  admin: boolean;
  onStrict: () => void;
  onLeave: () => void;
  /** Re-runs the check in place after adding a missing token permission. */
  onAgain?: () => void;
}) {
  const { t } = useLingui();
  const providerName = providerDisplayName(check?.providerKind);
  const words = useWayWords(server, address, providerName);
  const offWords = useWayOffWords();
  if (!check || check.ways.length === 0) return null;
  const flexible = check.sslMode === "flexible";
  const picked = wayOf(check, way, tunnel);
  const takeable = picked !== undefined && picked.off === "";
  // Why the default isn't the server's tunnel, where it runs one Dockwell can't use.
  const tunnelOff =
    way !== RouteWay.SERVER_TUNNEL
      ? check.ways.find((w) => w.way === RouteWay.SERVER_TUNNEL && w.off !== "")
      : undefined;
  const flexibleLine =
    flexible && way === RouteWay.PROXY ? (
      <StateLine status="degraded" action={admin ? <Act onClick={onStrict}>{t`Use Full (strict)`}</Act> : undefined}>
        {t`${check.zone} is set to Flexible, so Cloudflare reaches ${server} over HTTP`}
      </StateLine>
    ) : null;

  if (open) {
    return (
      <div className="domain-step-ways" role="radiogroup" aria-labelledby="domain-step-way">
        <div className="domain-step-ways-head">
          <span id="domain-step-way" className="dw-field-label">
            <Trans>Way in</Trans>
          </span>
          <span className="domain-step-muted">{t`${check.zone} is on ${providerName}`}</span>
        </div>
        {choices(check).map((w) => {
          const on = w.way === way && (w.tunnel === "" || w.tunnel === tunnel);
          const off = w.off !== "";
          return (
            <label key={`${w.way}-${w.tunnel}`} className={cx("domain-step-card", on && "is-on", off && "is-off")}>
              <input
                type="radio"
                name="domain-step-way"
                checked={on}
                disabled={off}
                onChange={() => {
                  onWay(w.way, w.tunnel);
                  onOpen(false);
                }}
                // The way already picked closes the cards too, which no change event says.
                onClick={() => {
                  if (on) onOpen(false);
                }}
              />
              <span className="domain-step-card-text">
                <span className="domain-step-card-name">{words.name(w, w.way)}</span>
                <span className="domain-step-card-hint">
                  {off ? offWords.off(w.off) : words.does(w, w.way, flexible)}
                  {!off && w.addsRule ? ` · ${t`Adds ${w.addsRule} to ${w.tunnelName}, once`}` : null}
                  {off && w.action ? (
                    <>
                      {" · "}
                      <OffAction option={w} onLeave={onLeave} onAgain={onAgain} />
                    </>
                  ) : null}
                </span>
              </span>
            </label>
          );
        })}
      </div>
    );
  }

  return (
    <dl className="domain-step-facts">
      <dt>
        <Trans>Way in</Trans>
      </dt>
      <dd className="domain-step-way">
        <span>{takeable ? words.name(picked, way) : t`None yet`}</span>
        {!takeable && picked ? (
          <StateLine
            status="down"
            action={picked.action ? <OffAction option={picked} onLeave={onLeave} onAgain={onAgain} /> : undefined}
          >
            {offWords.off(picked.off)}
          </StateLine>
        ) : null}
        {takeable && tunnelOff ? (
          // A default that moved off the server's tunnel says why as a warning, with what
          // fixes it, or Change where a rule catches the name first (the review's B-L3).
          <StateLine
            status="degraded"
            action={
              tunnelOff.action ? (
                <OffAction option={tunnelOff} onLeave={onLeave} onAgain={onAgain} />
              ) : tunnelOff.caughtBy ? (
                <Act onClick={() => onOpen(true)}>{t`Change`}</Act>
              ) : undefined
            }
          >
            {offWords.off(tunnelOff.off)}
          </StateLine>
        ) : null}
        {flexibleLine}
      </dd>
      <dd>
        <button
          type="button"
          className="domain-step-change"
          aria-label={t`Change the way in`}
          onClick={() => onOpen(true)}
        >
          <Trans>Change</Trans>
        </button>
      </dd>
    </dl>
  );
}
