// SPDX-License-Identifier: AGPL-3.0-only

/**
 * Scrolls an anchored Panel into view (clear of sticky top bars via CSS
 * scroll-margin-top) and moves focus to its heading with preventScroll so
 * keyboard and screen-reader users land at the target section.
 */
export function scrollToAnchorPanel(hash: string): boolean {
  const id = hash.replace(/^#/, "");
  if (!id) return false;
  const panel = document.getElementById(id);
  if (!panel) return false;
  panel.scrollIntoView?.({ block: "start" });
  const heading = panel.querySelector<HTMLElement>("h2.dw-panel-title[tabindex='-1']") ?? panel;
  heading.focus?.({ preventScroll: true });
  return true;
}
