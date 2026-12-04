// SPDX-License-Identifier: AGPL-3.0-only

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { keepFocusInView } from "./focusInView";

describe("keepFocusInView", () => {
  let stop: () => void = () => {};
  const scrolled = vi.fn();

  beforeEach(() => {
    document.body.innerHTML = `<nav><a href="#1">一</a><a href="#2">二</a></nav><div class="cm-editor"><div contenteditable="true" tabindex="0"></div></div>`;
    HTMLElement.prototype.scrollIntoView = scrolled;
    stop = keepFocusInView(document);
  });

  afterEach(() => {
    stop();
    scrolled.mockReset();
    vi.useRealTimers();
  });

  const link = () => document.querySelectorAll("a")[1] as HTMLElement;

  it("scrolls a control Tab moved to whole into view, at the nearest edge", () => {
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab" }));
    link().focus();
    expect(scrolled).toHaveBeenCalledWith({ block: "nearest", inline: "nearest" });
  });

  it("leaves focus a screen sets itself where it is", () => {
    link().focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  it("leaves focus a key moved where it is once the key is done", () => {
    vi.useFakeTimers();
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight" }));
    vi.runAllTimers();
    link().focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  it("leaves an editor, which scrolls itself, alone", () => {
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab" }));
    (document.querySelector("[contenteditable]") as HTMLElement).focus();
    expect(scrolled).not.toHaveBeenCalled();
  });

  it("stops when asked", () => {
    stop();
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab" }));
    link().focus();
    expect(scrolled).not.toHaveBeenCalled();
  });
});
