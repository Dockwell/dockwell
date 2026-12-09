// SPDX-License-Identifier: AGPL-3.0-only

import { describe, expect, it, vi } from "vitest";
import { checkChineseText } from "./phone-zh.ts";
import {
  type Box,
  clampLines,
  colourAlpha,
  type FocusPart,
  focusVerdict,
  type RingStyle,
  ringAdded,
  ringCutBy,
  shadows,
  strayEnglish,
  textCut,
} from "./phone-zh-rules.ts";

const box = (left: number, top: number, right: number, bottom: number): Box => ({ left, top, right, bottom });
const none: RingStyle = {
  outlineStyle: "none",
  outlineWidth: "0px",
  outlineColor: "rgb(0, 0, 0)",
  outlineOffset: "0px",
  boxShadow: "none",
};
const FOCUS_RING = "rgb(255, 255, 255) 0px 0px 0px 2px, rgb(36, 80, 214) 0px 0px 0px 4px";

describe("colours", () => {
  it("reads the alpha of every computed form", () => {
    expect(colourAlpha("rgb(36, 80, 214)")).toBe(1);
    expect(colourAlpha("rgba(0, 0, 0, 0)")).toBe(0);
    expect(colourAlpha("rgba(0, 0, 0, 0.25)")).toBe(0.25);
    expect(colourAlpha("transparent")).toBe(0);
    expect(colourAlpha("color(srgb 0.1 0.3 0.8 / 0)")).toBe(0);
    expect(colourAlpha("oklch(0.6 0.2 260 / 50%)")).toBe(0.5);
    expect(colourAlpha("oklch(0.6 0.2 260)")).toBe(1);
  });
});

describe("shadows", () => {
  it("splits layers outside parentheses and reads inset", () => {
    expect(shadows(`${FOCUS_RING}, rgb(36, 80, 214) 0px 0px 0px 2px inset`)).toEqual([
      { colour: "rgb(255, 255, 255)", x: 0, y: 0, blur: 0, spread: 2, inset: false },
      { colour: "rgb(36, 80, 214)", x: 0, y: 0, blur: 0, spread: 4, inset: false },
      { colour: "rgb(36, 80, 214)", x: 0, y: 0, blur: 0, spread: 2, inset: true },
    ]);
    expect(shadows("none")).toEqual([]);
  });
});

describe("a focus ring", () => {
  it("counts a ring in a colour that shows, and not a transparent outline", () => {
    const transparent = { ...none, outlineStyle: "solid", outlineWidth: "2px", outlineColor: "rgba(0, 0, 0, 0)" };
    expect(ringAdded(transparent, none)).toEqual([]);
    expect(ringAdded({ ...none, boxShadow: "rgba(0, 0, 0, 0) 0px 0px 0px 4px" }, none)).toEqual([]);
    const shown = ringAdded({ ...none, boxShadow: FOCUS_RING }, none);
    expect(shown.map((l) => l.reach.left)).toEqual([2, 4]);
  });

  it("doesn't count a resting shadow, or one focus takes away", () => {
    const resting = { ...none, boxShadow: "rgb(204, 204, 204) 0px 1px 0px 0px" };
    expect(ringAdded(resting, resting)).toEqual([]);
    expect(ringAdded(none, resting)).toEqual([]);
  });

  it("reaches as far as its outline's width and offset, and an inset ring stays inside", () => {
    const outline = ringAdded(
      { ...none, outlineStyle: "solid", outlineWidth: "2px", outlineColor: "rgb(36, 80, 214)", outlineOffset: "2px" },
      none,
    );
    expect(outline[0]?.reach).toEqual({ left: 4, top: 4, right: 4, bottom: 4 });
    const inset = ringAdded({ ...none, boxShadow: "rgb(36, 80, 214) 0px 0px 0px 2px inset" }, none);
    expect(inset[0]?.reach).toEqual({ left: 0, top: 0, right: 0, bottom: 0 });
  });

  it("is cut by a box it reaches past, on an axis that box clips", () => {
    const track: FocusPart["clippers"] = [{ name: "div.track", box: box(0, 10, 300, 54), x: true, y: true }];
    const reach = { left: 4, top: 4, right: 4, bottom: 4 };
    expect(ringCutBy(box(10, 10, 60, 54), reach, track)).toBe("div.track at its top edge, by 4 px");
    expect(ringCutBy(box(10, 16, 60, 48), reach, track)).toBeUndefined();
    expect(ringCutBy(box(10, 10, 60, 54), reach, [{ ...track[0], x: true, y: false } as never])).toBeUndefined();
  });

  it("passes when one part shows the ring whole, and says which box cuts it when none does", () => {
    const button: FocusPart = {
      name: "button",
      focused: { ...none, boxShadow: FOCUS_RING },
      resting: none,
      box: box(0, 0, 44, 44),
      clippers: [{ name: "div.track", box: box(0, 0, 300, 44), x: true, y: true }],
    };
    expect(focusVerdict([button])).toEqual({
      ring: false,
      why: "has its ring, on button, cut off by div.track at its left edge, by 4 px",
    });
    const inset: FocusPart = {
      ...button,
      name: "span",
      focused: { ...none, boxShadow: `${FOCUS_RING.split(",")[1]} inset` },
    };
    expect(focusVerdict([button, inset])).toEqual({ ring: true });
    expect(focusVerdict([{ ...button, focused: none }])).toEqual({ ring: false, why: "shows no focus ring" });
  });
});

describe("clipped text", () => {
  const line = box(20, 10, 200, 30);

  it("clamps lines to a box, and drops one it shows nothing of", () => {
    expect(clampLines([line, box(400, 10, 500, 30)], box(0, 0, 300, 100), true, true)).toEqual([box(20, 10, 200, 30)]);
  });

  it("keeps walking past a scroller, so a box round it clips what the scroller shows", () => {
    const scroller = {
      name: "div.scroller",
      box: box(0, 0, 400, 40),
      clipX: false,
      clipY: false,
      scrollX: true,
      scrollY: true,
      truncated: false,
    };
    const card = {
      ...scroller,
      name: "div.card",
      box: box(0, 0, 120, 40),
      clipX: true,
      clipY: true,
      scrollX: false,
      scrollY: false,
    };
    expect(textCut([line], [scroller, card], false)).toEqual({ cut: "horizontal", by: "div.card", truncated: false });
    // What the scroller has scrolled away isn't on the screen to be cut.
    expect(textCut([box(500, 10, 600, 30)], [scroller, card], false)).toBeUndefined();
    // Text the scroller holds inside the card passes.
    expect(textCut([box(10, 10, 100, 30)], [scroller, card], false)).toBeUndefined();
  });

  it("lets a truncated machine name through, and not truncated prose", () => {
    const cell = {
      name: "span.cell",
      box: box(0, 0, 100, 40),
      clipX: true,
      clipY: true,
      scrollX: false,
      scrollY: false,
      truncated: true,
    };
    expect(textCut([line], [cell], true)).toBeUndefined();
    expect(textCut([line], [cell], false)).toEqual({ cut: "horizontal", by: "span.cell", truncated: true });
  });
});

describe("English on a zh-CN screen", () => {
  const allow = ["Docker", "Docker Compose"];

  it("clears a deferred string only as the whole text, or the start of a templated one", () => {
    expect(strayEnglish({ text: "Restart", where: "button" }, { allow, deferred: ["Restart"] })).toEqual([]);
    expect(strayEnglish({ text: "Restart now", where: "button" }, { allow, deferred: ["Restart"] })).toEqual([
      "Restart",
      "now",
    ]);
    expect(
      strayEnglish(
        { text: "Deploy 1a2b3c4 to web", where: "span" },
        { allow, names: ["web"], deferred: ["Deploy {commit} to"] },
      ),
    ).toEqual(["web"]);
    expect(
      strayEnglish({ text: "Then Deploy 1a2b3c4 to", where: "span" }, { allow, deferred: ["Deploy {commit} to"] }),
    ).toEqual(["Then", "Deploy", "to"]);
  });

  it("clears a deferred string anywhere inside the control plane's own text", () => {
    expect(
      strayEnglish(
        { text: "Restart web", where: "h2", inServerText: true, inName: true },
        { allow, names: ["web"], deferred: ["Restart"] },
      ),
    ).toEqual([]);
  });

  it("takes a quoted part of a deferred string as {text}", () => {
    const failed = 'The build failed at step 4 of 4, "RUN make": its log marks what it printed last';
    expect(
      strayEnglish(
        { text: failed, where: "div" },
        { allow, deferred: ["The build failed at step {n} of {n}, {text}: its log marks what it printed last"] },
      ),
    ).toEqual([]);
  });

  it("allows a one-word held name only inside a name or a translated sentence, and one of several words anywhere", () => {
    expect(strayEnglish({ text: "data", where: "dt" }, { allow, names: ["data"] })).toEqual(["data"]);
    expect(strayEnglish({ text: "data volume", where: "dt" }, { allow, names: ["data"] })).toEqual(["data", "volume"]);
    expect(strayEnglish({ text: "告警触发：data 未通过健康检查", where: "div" }, { allow, names: ["data"] })).toEqual(
      [],
    );
    expect(strayEnglish({ text: "data", where: "h1", inName: true }, { allow, names: ["data"] })).toEqual([]);
    expect(strayEnglish({ text: "打开 Mira Chen 的", where: "p" }, { allow, names: ["Mira Chen"] })).toEqual([]);
  });

  it("allows product names, addresses and code anywhere, longest name first", () => {
    expect(
      strayEnglish({ text: "用 Docker Compose 部署 ghcr.io/acme/web:1.2 到 /srv/app", where: "p" }, { allow }),
    ).toEqual([]);
    expect(strayEnglish({ text: "Add server", where: "button" }, { allow })).toEqual(["Add", "server"]);
  });
});

it("allows an English receiver reply inside a delivery, and catches English wording beside it", async () => {
  const delivery = document.createElement("div");
  delivery.className = "alerts-delivery-words";
  const sentence = document.createTextNode("接收方拒绝了消息。");
  const reply = document.createElement("span");
  reply.className = "alerts-receiver-reply";
  reply.textContent = "接收方回复 ";
  const quote = document.createElement("q");
  quote.translate = false;
  quote.textContent = "Permission denied by webhook";
  reply.append(quote);
  delivery.append(sentence, reply);
  document.body.append(delivery);
  const page = { evaluate: vi.fn((read, arg) => read(arg)) };
  try {
    expect(await checkChineseText(page)).toEqual([]);
    sentence.textContent = "The receiver refused the message.";
    expect(await checkChineseText(page)).toEqual([
      'English [The, receiver, refused, the, message] in div.alerts-delivery-words: "The receiver refused the message."',
    ]);
  } finally {
    delivery.remove();
  }
});
