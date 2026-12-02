// SPDX-License-Identifier: AGPL-3.0-only

import type { ReactNode } from "react";

import { cx } from "../../lib/cx";
import { STATUS, type Status } from "../../lib/status";
import { useUIStrings } from "../../lib/strings";
import { Glyph } from "../Glyph/Glyph";
import "./StatusBadge.css";

export interface StatusBadgeProps {
  status: Status;
  /** Defaults to the status word ("Healthy"). Pass a server or app name to label the subject instead. */
  label?: ReactNode;
  /**
   * The label says the state in other words, such as "Live", so screen readers
   * hear that alone, and not the status's own word before it.
   */
  labelIsState?: boolean;
  /**
   * The state in words more exact than the status's own, such as "Waiting for its agent" for one drawn stopped:
   * what screen readers hear before a label that names the subject.
   */
  stateWord?: string;
  /** Muted trailing text, such as "for 6 min". */
  meta?: ReactNode;
  /** dot in tables, lists and timelines; pill in headers and cards where the status is the headline. */
  variant?: "dot" | "pill";
  title?: string;
  className?: string;
}

/**
 * The state of a server, app, deploy or job as a shape, a word and a colour
 * together, so it reads without colour and in grayscale.
 */
export function StatusBadge({
  status,
  label,
  labelIsState = false,
  stateWord,
  meta,
  variant = "dot",
  title,
  className,
}: StatusBadgeProps) {
  const spec = STATUS[status];
  const statusWords = useUIStrings().status;
  const word = stateWord ?? statusWords[status];
  const shown = label === undefined ? word : label;
  // When the label names the subject, screen readers still hear the state.
  const announceWord = shown !== word && !labelIsState;
  return (
    <span className={cx("dw-status", `dw-status-${variant}`, `dw-tone-${spec.tone}`, className)} title={title}>
      <Glyph shape={spec.shape} size={variant === "pill" ? 8 : 10} />
      {announceWord ? <span className="dw-sr">{word}: </span> : null}
      {shown ? (
        <span className="dw-status-label" title={typeof shown === "string" && !title ? shown : undefined}>
          {shown}
        </span>
      ) : null}
      {meta ? <span className="dw-status-meta">{meta}</span> : null}
    </span>
  );
}
