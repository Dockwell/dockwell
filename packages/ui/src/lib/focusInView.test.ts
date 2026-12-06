// SPDX-License-Identifier: AGPL-3.0-only

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { keepFocusInView } from "./focusInView";

/** Gives an element a box on the screen, and what it holds, as jsdom lays nothing out. */
function place(el: Element, left: number, top: number, width: number, height: number, holds = { width, height }) {
  el.getBoundingClientRect = () => DOMRect.fromRect({ x: left, y: top, width, height });
  for (const [key, value] of Object.entries({
    clientWidth: width,
    clientHeight: height,
    scrollWidth: holds.width,
    scrollHeight: holds.height,
  })) {
    Object.defineProperty(el, key, { configurable: true, value });
  }
}

const tab = () => window.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab", bubbles: true }));

describe("keepFocusInView", () => {
  let stop: () => void = () => {};
  const scrolled = vi.fn();
  let nav: HTMLElement;
  let hidden: HTMLElement;
  let shown: HTMLElement;

  beforeEach(() => {
    document.body.innerHTML = `<nav style="overflow-x: auto"><a href="#1">一</a><a href="#2">二</a><span tabindex="0" contenteditable="false">三</span><div tabindex="0" id="tall"></div><div style="position: sticky"><button>四</button></div></nav><div class="cm-editor" style="overflow: auto"><div contenteditable="true" tabindex="0"></div></div>`;
    nav = document.querySelector("nav") as HTMLElement;
    nav.scrollBy = scrolled;
    const links = [...document.querySelectorAll<HTMLElement>("a")];
    shown = links[0] as HTMLElement;
    hidden = links[1] as HTMLElement;
    // A row 300 px wide that holds 500: the first link is wholly in it, ring and all; the second runs past its end.
    place(nav, 0, 100, 300, 52, { width: 500, height: 52 });
    place(shown, 4, 104, 120, 44);
    place(hidden, 250, 104, 120, 44);
    stop = keepFocusInView(document);
  });

  afterEach(() => {
    stop();
    scrolled.mockReset();
    vi.useRealTimers();
  });

  it("scrolls the box that cuts off a control Tab moved to, by enough to show it and its ring", () => {
    tab();
    hidden.focus();
    expect(scrolled).toHaveBeenCalledWith({ left: 74, top: 0, behavior: "instant" });
  });

  // #975's review, M1: a control wholly in view is left where it is, so the page never creeps.
  it("leaves a control wholly in view, ring and all, where it is", () => {
    tab();
    shown.focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  it("leaves a control pinned in a sticky bar where it is, as scrolling can't move it", () => {
    const button = document.querySelector("button") as HTMLElement;
    place(button, 280, 104, 44, 44);
    tab();
    button.focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  it("leaves focus a screen sets itself where it is", () => {
    hidden.focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  // The review's L1: a handler that took the key keeps its own choice, preventScroll included.
  it("leaves focus a handler moved, having taken the key, as it asked", () => {
    hidden.addEventListener("keydown", (event) => {
      event.preventDefault();
      hidden.focus({ preventScroll: true });
    });
    hidden.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab", bubbles: true, cancelable: true }));
    expect(scrolled).not.toHaveBeenCalled();
  });

  it("counts only the key's own move, once", () => {
    vi.useFakeTimers();
    tab();
    vi.runAllTimers();
    hidden.focus();
    expect(scrolled).not.toHaveBeenCalled();
    tab();
    shown.focus();
    hidden.focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  // The review's L4: only an editor that takes keys scrolls itself.
  it("leaves an editor alone, and not what says it isn't editable", () => {
    tab();
    (document.querySelector('[contenteditable="true"]') as HTMLElement).focus();
    expect(scrolled).not.toHaveBeenCalled();
    const plain = document.querySelector('[contenteditable="false"]') as HTMLElement;
    place(plain, 280, 104, 60, 44);
    tab();
    plain.focus();
    expect(scrolled).toHaveBeenCalledTimes(1);
  });

  it("scrolls one larger than the box it scrolls in only along the axis it fits", () => {
    const tall = document.getElementById("tall") as HTMLElement;
    place(nav, 0, 100, 300, 52, { width: 500, height: 400 });
    place(tall, 250, 60, 120, 400);
    tab();
    tall.focus();
    expect(scrolled).toHaveBeenCalledWith({ left: 74, top: 0, behavior: "instant" });
    scrolled.mockReset();
    place(tall, -100, 60, 600, 400);
    tall.blur();
    tab();
    tall.focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  it("stops when asked", () => {
    stop();
    tab();
    hidden.focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  // #1206 audit's review, M3: a cell that scrolls under a pinned name or a row's actions
  // is hidden though it's inside the box, so those cells count as the box's edges.
  it("brings a control out from under a scrolling table's pinned columns, at either end", () => {
    document.body.innerHTML = `<div class="dw-table-wrap is-overflowing" style="overflow-x: auto"><table><tbody><tr><td class="is-primary is-pinned-start"><a href="#n">name</a></td><td><a href="#m">middle</a></td><td><a href="#e">early</a></td><td class="is-actions"><button>More</button></td></tr></tbody></table></div>`;
    const wrap = document.querySelector(".dw-table-wrap") as HTMLElement;
    const scroll = vi.fn();
    wrap.scrollBy = scroll;
    const [name, middle, early] = [...document.querySelectorAll<HTMLElement>("td")];
    // A 600 px table that holds 900, its name pinned to 160 px and its actions from 540.
    place(wrap, 0, 0, 600, 48, { width: 900, height: 48 });
    place(name as HTMLElement, 0, 0, 160, 48);
    place(document.querySelector(".is-actions") as HTMLElement, 540, 0, 60, 48);
    // A link at 505 to 569 is inside the box, and under the actions cell from 540.
    const link = middle?.querySelector("a") as HTMLElement;
    place(link, 505, 12, 64, 24);
    tab();
    link.focus();
    expect(scroll).toHaveBeenLastCalledWith({ left: 33, top: 0, behavior: "instant" });
    // One that has scrolled under the pinned name, at 120 to 180, comes back past it.
    const back = early?.querySelector("a") as HTMLElement;
    place(back, 120, 12, 60, 24);
    tab();
    back.focus();
    expect(scroll).toHaveBeenLastCalledWith({ left: -44, top: 0, behavior: "instant" });
    // A pinned cell's own control, in view, is left where it is: its neighbours aren't its edges.
    scroll.mockReset();
    const own = name?.querySelector("a") as HTMLElement;
    place(own, 16, 12, 100, 24);
    tab();
    own.focus();
    expect(scroll).not.toHaveBeenCalled();
  });
});
