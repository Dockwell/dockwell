// SPDX-License-Identifier: AGPL-3.0-only

import { useLingui } from "@lingui/react/macro";
import { type ReactNode, useCallback } from "react";

import { formatDateTime, useDisplayTimeZone } from "../../lib/format";
import { useTimeWords } from "../../lib/time";
import { useAgoNow, useControlPlaneNow } from "../servers/useFleet";

const DAY = 24 * 60 * 60 * 1000;

/**
 * When something was, said one way for every time a person reads: "17 min ago"
 * under a day and a date after, in the person's time zone (Profile › Time zone),
 * with the exact time on hover. It keeps counting, on the control plane's clock.
 * children puts the words in a sentence, such as "The backup from 9 min ago". Past
 * instants only: a time to come reads as a moment ago, as a clock a little ahead
 * would otherwise give (#1206 audit's review, L7).
 */
export function When({
  at,
  children,
  className,
  precise = false,
}: {
  at: Date;
  children?: (words: string) => ReactNode;
  className?: string;
  /**
   * Past a day, the date and the time of day, for where the time is what someone
   * chooses by, as between a day's backups (#1206 audit's review, M8).
   */
  precise?: boolean;
}) {
  const { i18n } = useLingui();
  const words = useTimeWords();
  const now = useAgoNow(at);
  // A change of time zone moves the date and the hover's time, which no prop says.
  useDisplayTimeZone();
  const said = precise && now - at.getTime() >= DAY ? formatDateTime(at, i18n.locale) : words.ago(at, now);
  return (
    <time dateTime={at.toISOString()} title={formatDateTime(at, i18n.locale)} className={className}>
      {children ? children(said) : said}
    </time>
  );
}

/**
 * How long something has gone on since it began, for "Down for 18 min", with when
 * it began on hover. children puts the length in a sentence.
 */
export function Lasting({
  since,
  children,
  className,
}: {
  since: Date;
  children: (span: string) => ReactNode;
  className?: string;
}) {
  const { i18n } = useLingui();
  const words = useTimeWords();
  const now = useAgoNow(since);
  useDisplayTimeZone();
  return (
    <time dateTime={since.toISOString()} title={formatDateTime(since, i18n.locale)} className={className}>
      {children(words.span(Math.max(0, now - since.getTime())))}
    </time>
  );
}

/**
 * The same words as When, for a sentence built as a string, such as a summary line or
 * a title: "9 min ago" under a day, a date after, in the person's time zone. Past
 * instants only, as When's are. It moves every 30 s.
 */
export function useWhenWords(): (at: Date) => string {
  const words = useTimeWords();
  const now = useControlPlaneNow(30_000);
  const zone = useDisplayTimeZone();
  // biome-ignore lint/correctness/useExhaustiveDependencies: a change of zone moves the words a date takes.
  return useCallback((at: Date) => words.ago(at, now), [words, now, zone]);
}
