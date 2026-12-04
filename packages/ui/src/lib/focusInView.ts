// SPDX-License-Identifier: AGPL-3.0-only

/** What takes keys of its own, and scrolls itself. */
const OWN_SCROLL =
  '.cm-editor, .xterm, [contenteditable=""], [contenteditable="true" i], [contenteditable="plaintext-only" i]';

/** Whether a box round el that clips or scrolls cuts any of it off. */
function cutOff(el: Element, doc: Document): boolean {
  const view = doc.defaultView;
  if (!view) return false;
  const r = el.getBoundingClientRect();
  for (let c = el.parentElement; c && c !== doc.body && c !== doc.documentElement; c = c.parentElement) {
    const st = view.getComputedStyle(c);
    if (st.overflowX === "visible" && st.overflowY === "visible") continue;
    const box = c.getBoundingClientRect();
    const left = box.left + c.clientLeft;
    const top = box.top + c.clientTop;
    if (
      r.left < left - 0.5 ||
      r.top < top - 0.5 ||
      r.right > left + c.clientWidth + 0.5 ||
      r.bottom > top + c.clientHeight + 0.5
    ) {
      return true;
    }
  }
  return false;
}

/**
 * Scrolls a control Tab just moved focus to whole into view, with the room for its
 * ring its scroll-margin keeps (base.css), when a box round it that scrolls cuts it
 * off. A browser leaves one it can partly see where it is, as along a row that
 * scrolls sideways, so its ring and part of its label stay cut off (#975). A control
 * wholly in view, as in a sticky bar, is left alone, so the page never creeps under
 * it. Only the browser's own Tab counts: a handler that took the key, and moves
 * focus itself, keeps its own choice, preventScroll included. Returns what stops it.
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
    if (!(el instanceof HTMLElement) || el.closest(OWN_SCROLL)) return;
    const box = el.getBoundingClientRect();
    // One taller or wider than the screen can't be shown whole; the browser's own scroll is the best there is.
    if (view && (box.height > view.innerHeight || box.width > view.innerWidth)) return;
    if (cutOff(el, doc)) el.scrollIntoView({ block: "nearest", inline: "nearest" });
  };
  view?.addEventListener("keydown", onKey);
  doc.addEventListener("focusin", onFocus);
  return () => {
    done();
    view?.removeEventListener("keydown", onKey);
    doc.removeEventListener("focusin", onFocus);
  };
}
