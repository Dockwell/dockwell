// SPDX-License-Identifier: AGPL-3.0-only

/** What takes keys of its own, and scrolls itself. */
const OWN_SCROLL =
  '.cm-editor, .xterm, [contenteditable=""], [contenteditable="true" i], [contenteditable="plaintext-only" i]';

/** How far a focus ring reaches past its control: --focus-ring's 2 px gap and 2 px of colour. */
const RING = 4;

/** Whether el, or anything between it and the box it scrolls in, is pinned in a sticky or fixed bar. */
function pinned(el: Element, scroller: Element, view: Window): boolean {
  for (let c: Element | null = el; c && c !== scroller; c = c.parentElement) {
    const position = view.getComputedStyle(c).position;
    if (position === "sticky" || position === "fixed") return true;
  }
  return false;
}

/**
 * The part of a scrolling table's box a cell can be seen in: past the cells pinned at
 * its row's start, and before the one pinned at its end, as a sticky cell covers what
 * scrolls under it (#1206 audit's review, M3). The box itself for anything else.
 */
function seenAlong(el: Element, scroller: Element, left: number, right: number): [number, number] {
  if (!scroller.matches(".is-overflowing")) return [left, right];
  const row = el.closest("tr");
  if (!row || !scroller.contains(row) || el.closest(".is-pinned-start, .is-actions")) return [left, right];
  let from = left;
  let to = right;
  for (const cell of row.querySelectorAll(":scope > .is-pinned-start")) {
    from = Math.max(from, cell.getBoundingClientRect().right);
  }
  const end = row.querySelector(":scope > .is-actions");
  if (end) to = Math.min(to, end.getBoundingClientRect().left);
  return from < to ? [from, to] : [left, right];
}

/** How far a box must scroll along one axis to show from..to whole inside start..end, or 0 when it shows already or can't. */
function shortBy(from: number, to: number, start: number, end: number): number {
  if (to - from > end - start) return 0;
  if (from < start - 0.5) return from - start;
  if (to > end + 0.5) return to - end;
  return 0;
}

/**
 * Scrolls a control Tab just moved focus to, with its ring, into view inside each box
 * round it that scrolls and cuts it off. A browser leaves one it can partly see where
 * it is, as along a row that scrolls sideways, and leaves one flush with a box's edge,
 * its ring cut off (#975). A control wholly in view with its ring is left alone, as is
 * one pinned in a sticky or fixed bar, which scrolling can't move, so the page never
 * creeps under it. In a table that scrolls sideways, a cell's pinned neighbours count
 * as the box's edges, so nothing is focused under them; the page itself is the browser's to scroll. Only the browser's own
 * Tab counts: a handler that took the key, and moves focus itself, keeps its own
 * choice, preventScroll included. Returns what stops it.
 */
export function keepFocusInView(doc: Document = document): () => void {
  const view = doc.defaultView;
  let moving = false;
  let reset: ReturnType<typeof setTimeout> | undefined;
  const done = () => {
    moving = false;
    clearTimeout(reset);
  };
  // On the window, as the key bubbles out: whatever handles it inside has had its turn.
  const onKey = (event: KeyboardEvent) => {
    if (event.key !== "Tab" || event.defaultPrevented) return;
    moving = true;
    clearTimeout(reset);
    // Focus moves as the key's default action, before a task runs.
    reset = setTimeout(done, 0);
  };
  const onFocus = (event: FocusEvent) => {
    if (!moving) return;
    done();
    const el = event.target;
    if (!view || !(el instanceof HTMLElement) || el.closest(OWN_SCROLL)) return;
    for (let c = el.parentElement; c && c !== doc.body && c !== doc.documentElement; c = c.parentElement) {
      const st = view.getComputedStyle(c);
      if (st.overflowX === "visible" && st.overflowY === "visible") continue;
      if (c.scrollWidth <= c.clientWidth && c.scrollHeight <= c.clientHeight) continue;
      if (pinned(el, c, view)) return;
      const r = el.getBoundingClientRect();
      const box = c.getBoundingClientRect();
      const left = box.left + c.clientLeft;
      const top = box.top + c.clientTop;
      const [from, to] = seenAlong(el, c, left, left + c.clientWidth);
      const dx = shortBy(r.left - RING, r.right + RING, from, to);
      const dy = shortBy(r.top - RING, r.bottom + RING, top, top + c.clientHeight);
      if (dx !== 0 || dy !== 0) c.scrollBy({ left: dx, top: dy, behavior: "instant" });
    }
  };
  view?.addEventListener("keydown", onKey);
  doc.addEventListener("focusin", onFocus);
  return () => {
    done();
    view?.removeEventListener("keydown", onKey);
    doc.removeEventListener("focusin", onFocus);
  };
}
