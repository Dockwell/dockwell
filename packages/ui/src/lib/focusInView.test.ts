// SPDX-License-Identifier: AGPL-3.0-only

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { keepFocusInView } from "./focusInView";

/** Gives an element a box on the screen, as jsdom lays nothing out. */
function place(el: Element, left: number, top: number, width: number, height: number) {
  el.getBoundingClientRect = () => DOMRect.fromRect({ x: left, y: top, width, height });
  Object.defineProperty(el, "clientWidth", { configurable: true, value: width });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: height });
}

const tab = () => window.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab", bubbles: true }));

describe("keepFocusInView", () => {
  let stop: () => void = () => {};
  const scrolled = vi.fn();
  let nav: HTMLElement;
  let hidden: HTMLElement;
  let shown: HTMLElement;

  beforeEach(() => {
    document.body.innerHTML = `<nav style="overflow-x: auto"><a href="#1">一</a><a href="#2">二</a><span tabindex="0" contenteditable="false">三</span></nav><div class="cm-editor"><div contenteditable="true" tabindex="0"></div></div><div tabindex="0" id="tall"></div>`;
    HTMLElement.prototype.scrollIntoView = scrolled;
    nav = document.querySelector("nav") as HTMLElement;
    [shown, hidden] = [...document.querySelectorAll("a")] as HTMLElement[];
    // A row 300 px wide: the first link is wholly in it, the second runs past its end.
    place(nav, 0, 100, 300, 52);
    place(shown as HTMLElement, 4, 104, 120, 44);
    place(hidden as HTMLElement, 250, 104, 120, 44);
    stop = keepFocusInView(document);
  });

  afterEach(() => {
    stop();
    scrolled.mockReset();
    vi.useRealTimers();
  });

  it("scrolls a control Tab moved to, which a box that scrolls cuts off, whole into view at the nearest edge", () => {
    tab();
    hidden.focus();
    expect(scrolled).toHaveBeenCalledWith({ block: "nearest", inline: "nearest" });
  });

  // #975's review, M1: a control in a sticky bar is wholly in view, and moving the page for it made the page creep.
  it("leaves a control wholly in view where it is", () => {
    tab();
    shown.focus();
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

  it("leaves one taller than the screen to the browser's own scroll", () => {
    const tall = document.getElementById("tall") as HTMLElement;
    nav.append(tall);
    place(tall, 250, 104, 120, window.innerHeight + 100);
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
});
