// SPDX-License-Identifier: AGPL-3.0-only

import { useCallback, useEffect, useState } from "react";

/**
 * How wide an element is, followed as it changes, for a list that lays out its
 * columns by the room it has rather than the window's. Undefined until it's
 * laid out, and where nothing can measure it.
 */
export function useWidth<T extends HTMLElement>(): [(el: T | null) => void, number | undefined] {
  const [el, setEl] = useState<T | null>(null);
  const [width, setWidth] = useState<number | undefined>(undefined);
  useEffect(() => {
    if (!el) return;
    const measure = () => setWidth(el.getBoundingClientRect().width || undefined);
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const seen = new ResizeObserver(measure);
    seen.observe(el);
    return () => seen.disconnect();
  }, [el]);
  const ref = useCallback((next: T | null) => setEl(next), []);
  return [ref, width];
}
