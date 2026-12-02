// SPDX-License-Identifier: AGPL-3.0-only

import { cx } from "@dockwell/ui";
import { type CSSProperties, useLayoutEffect, useRef, useState } from "react";

import "./MiddleName.css";

/** How much of a long name's end stays in sight, as servers differ there most. */
const TAIL = 8;

/** How much of an address's end to keep in sight: an IPv6 address's last two groups, where two differ most. */
export function addressTail(address: string): number {
  if (!address.includes(":")) return TAIL;
  const groups = address.split(":");
  return Math.min(address.length, groups.slice(-2).join(":").length);
}

/**
 * A name that's too long for its line, shortened in the middle, so both its start and
 * its end stay in sight, with the whole of it on hover (#821). Its text is the whole
 * name, for copying and for anyone reading the page out.
 */
export function MiddleName({
  name,
  className,
  tail = TAIL,
  fit = false,
  whole = fit,
}: {
  name: string;
  className?: string;
  tail?: number;
  /** Fills the box it's in, its start giving up room first, as in a table's cell; it reads whole too. */
  fit?: boolean;
  /**
   * Says the name whole to assistive tech beside the shortened one it hides, for a name an
   * aria-labelledby reads: a browser reads the start and end boxes as two words.
   */
  whole?: boolean;
}) {
  const long = name.length > tail * 2;
  const box = useRef<HTMLSpanElement>(null);
  const fitting = useFittingChars(box, fit && long ? name : "");
  // Where it's measured, it's cut by its characters, with the ellipsis its own: a gap before the end
  // would read as a space in an address. Where it can't be, CSS cuts the start.
  const cut = fitting !== undefined && fitting < name.length;
  // A character to spare, as a fallback font's ellipsis can be wider than one; what's left over falls after the end.
  const head = cut ? `${name.slice(0, Math.max(1, fitting - tail - 2))}…` : long ? name.slice(0, -tail) : name;
  const shown = (
    <span
      ref={box}
      className={cx("middle-name", fit && "is-fit", cut && "is-cut", className)}
      aria-hidden={(whole && long) || undefined}
      title={name}
      // How much room the end takes, so a name fit to its box leaves it that (MiddleName.css).
      style={long ? ({ "--middle-tail": `${tail}ch` } as CSSProperties) : undefined}
    >
      <span className="middle-name-head">{head}</span>
      {long ? <span className="middle-name-tail">{name.slice(-tail)}</span> : null}
      {fit && long ? (
        <span className="middle-name-probe" aria-hidden="true">
          {name}
        </span>
      ) : null}
    </span>
  );
  // One whole word, unsplit, reads as it is.
  if (!whole || !long) return shown;
  return (
    <>
      <span className="dw-sr">{name}</span>
      {shown}
    </>
  );
}

/** A line that names a server, with the name shortened in the middle where it's long. */
export function NamedLine({ text, name }: { text: string; name?: string }) {
  const at = name ? text.indexOf(name) : -1;
  if (!name || at < 0) return <>{text}</>;
  return (
    <>
      {text.slice(0, at)}
      <MiddleName name={name} />
      {text.slice(at + name.length)}
    </>
  );
}

/**
 * How many of a monospace name's characters fit the width of the box it's in, as the box
 * changes size, or undefined where nothing can be measured, as in a test's DOM. The box's
 * width mustn't follow its text, or each cut would make the next: a block, or a flex item
 * that grows.
 */
function useFittingChars(box: { current: HTMLSpanElement | null }, name: string): number | undefined {
  const [fitting, setFitting] = useState<number>();
  useLayoutEffect(() => {
    const el = box.current;
    if (!name || !el || typeof ResizeObserver === "undefined") return;
    const measure = () => {
      const probe = el.querySelector<HTMLElement>(".middle-name-probe");
      const each = probe ? probe.getBoundingClientRect().width / name.length : 0;
      const room = el.getBoundingClientRect().width;
      setFitting(each > 0 && room > 0 ? Math.floor(room / each + 0.01) : undefined);
    };
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, [box, name]);
  return fitting;
}
