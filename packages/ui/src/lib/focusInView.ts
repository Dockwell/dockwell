// SPDX-License-Identifier: AGPL-3.0-only

/** Keys that move focus from one control to the next: Tab, and the arrows and ends of a roving group. */
const MOVES = new Set(["Tab", "ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Home", "End"]);

/** What takes keys of its own, and scrolls itself. */
const OWN_SCROLL = ".cm-editor, .xterm, [contenteditable]";

/**
 * Scrolls a control a key just moved focus to whole into view, with the room for its
 * ring its scroll-margin keeps (base.css). A browser leaves one it can partly see
 * where it is, as along a row that scrolls sideways, so its ring and part of its
 * label stay cut off (#975). Only a key's move counts: focus a screen sets itself,
 * which may ask not to scroll, is left as it is. Returns what stops it.
 */
export function keepFocusInView(doc: Document = document): () => void {
  let moving = false;
  let reset: ReturnType<typeof setTimeout> | undefined;
  const onKey = (event: KeyboardEvent) => {
    if (!MOVES.has(event.key)) return;
    moving = true;
    clearTimeout(reset);
    // Focus moves while the key is handled, or as its default action, both before a task runs.
    reset = setTimeout(() => {
      moving = false;
    }, 0);
  };
  const onFocus = (event: FocusEvent) => {
    const el = event.target;
    if (!moving || !(el instanceof HTMLElement) || el.closest(OWN_SCROLL)) return;
    const view = doc.defaultView;
    const box = el.getBoundingClientRect();
    // One taller or wider than the screen can't be shown whole; the browser's own scroll is the best there is.
    if (view && (box.height > view.innerHeight || box.width > view.innerWidth)) return;
    el.scrollIntoView({ block: "nearest", inline: "nearest" });
  };
  doc.addEventListener("keydown", onKey, true);
  doc.addEventListener("focusin", onFocus);
  return () => {
    clearTimeout(reset);
    doc.removeEventListener("keydown", onKey, true);
    doc.removeEventListener("focusin", onFocus);
  };
}
