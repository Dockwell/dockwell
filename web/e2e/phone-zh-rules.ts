// SPDX-License-Identifier: AGPL-3.0-only

// The rules phone-zh.ts judges a screen by, as plain functions of what it reads off
// the page, so each can be tested on its own (phone-zh-rules.test.ts): whether a
// colour shows, what a focus ring is and how far it reaches, what a box that clips
// or scrolls leaves of a line of text, and which English a screen may show.

/** A box on the screen, in CSS px. */
export interface Box {
  left: number;
  top: number;
  right: number;
  bottom: number;
}

/** How far something reaches past a box on each side, in CSS px; less than 0 is inside it. */
export type Reach = Box;

/** The alpha of a computed CSS colour, from 0 (transparent) to 1. */
export function colourAlpha(colour: string): number {
  const c = colour.trim().toLowerCase();
  if (c === "" || c === "transparent" || c === "none") return 0;
  const fn = /^([a-z-]+)\((.*)\)$/s.exec(c);
  if (!fn) return 1;
  const name = fn[1] ?? "";
  const args = fn[2] ?? "";
  let alpha: string | undefined;
  const slash = args.lastIndexOf("/");
  if (slash !== -1) alpha = args.slice(slash + 1).trim();
  else if (/^(rgb|hsl)a?$/.test(name)) alpha = args.split(",")[3]?.trim();
  if (alpha === undefined) return 1;
  if (alpha === "none") return 0;
  const n = alpha.endsWith("%") ? Number.parseFloat(alpha) / 100 : Number.parseFloat(alpha);
  return Number.isFinite(n) ? Math.max(0, Math.min(1, n)) : 1;
}

/** Splits a CSS value at a separator outside any parentheses. */
function splitTop(value: string, separator: string): string[] {
  const out: string[] = [];
  let depth = 0;
  let from = 0;
  for (let i = 0; i < value.length; i++) {
    const ch = value[i];
    if (ch === "(") depth++;
    else if (ch === ")") depth = Math.max(0, depth - 1);
    else if (depth === 0 && ch === separator) {
      out.push(value.slice(from, i));
      from = i + 1;
    }
  }
  out.push(value.slice(from));
  return out.map((part) => part.trim()).filter(Boolean);
}

/** One layer of a box-shadow. */
export interface Shadow {
  colour: string;
  x: number;
  y: number;
  blur: number;
  spread: number;
  inset: boolean;
}

/** A computed box-shadow's layers, such as "rgb(36, 80, 214) 0px 0px 0px 4px, ...". */
export function shadows(value: string): Shadow[] {
  if (!value || value.trim() === "none") return [];
  return splitTop(value, ",").map((layer) => {
    let colour = "currentcolor";
    let inset = false;
    const lengths: number[] = [];
    for (const token of splitTop(layer, " ")) {
      if (token === "inset") inset = true;
      else if (/^-?(\d+\.?\d*|\.\d+)(px)?$/.test(token)) lengths.push(Number.parseFloat(token));
      else colour = token;
    }
    const [x = 0, y = 0, blur = 0, spread = 0] = lengths;
    return { colour, x, y, blur, spread, inset };
  });
}

/** Whether a shadow draws anything: a colour that shows, and a size or an offset. */
export function shadowShows(s: Shadow): boolean {
  return colourAlpha(s.colour) > 0 && (s.blur > 0 || s.spread > 0 || s.x !== 0 || s.y !== 0);
}

/** What a part's computed style says of its outline and its shadows. */
export interface RingStyle {
  outlineStyle: string;
  outlineWidth: string;
  outlineColor: string;
  outlineOffset: string;
  boxShadow: string;
}

/** One thing that draws round a part: an outline or a shadow, and how far past its border box it reaches. */
export interface RingLayer {
  key: string;
  reach: Reach;
}

/** The outline and the shadows a style draws that show: a colour you can see, at a size. */
export function ringLayers(s: RingStyle): RingLayer[] {
  const out: RingLayer[] = [];
  const width = Number.parseFloat(s.outlineWidth) || 0;
  if (s.outlineStyle !== "none" && s.outlineStyle !== "hidden" && width > 0 && colourAlpha(s.outlineColor) > 0) {
    const offset = Number.parseFloat(s.outlineOffset) || 0;
    const r = offset + width;
    out.push({
      key: `outline ${s.outlineStyle} ${width} ${s.outlineColor} ${offset}`,
      reach: { left: r, top: r, right: r, bottom: r },
    });
  }
  for (const sh of shadows(s.boxShadow)) {
    if (!shadowShows(sh)) continue;
    const grow = sh.spread + sh.blur;
    out.push({
      key: `shadow${sh.inset ? " inset" : ""} ${sh.colour} ${sh.x} ${sh.y} ${sh.blur} ${sh.spread}`,
      // An inset shadow draws inside the border box.
      reach: sh.inset
        ? { left: 0, top: 0, right: 0, bottom: 0 }
        : { left: grow - sh.x, top: grow - sh.y, right: grow + sh.x, bottom: grow + sh.y },
    });
  }
  return out;
}

/** What focus adds that shows: the layers drawn when focused that aren't drawn at rest. */
export function ringAdded(focused: RingStyle, resting: RingStyle): RingLayer[] {
  const rest = new Set(ringLayers(resting).map((l) => l.key));
  return ringLayers(focused).filter((l) => !rest.has(l.key));
}

/** A box round a part that clips what's past it, along the axes it clips. */
export interface Clipper {
  name: string;
  box: Box;
  x: boolean;
  y: boolean;
}

/**
 * The first box that cuts more than slack px off a ring of this reach round a border
 * box, if one does, with the edge it cuts and by how much.
 */
export function ringCutBy(border: Box, reach: Reach, clippers: readonly Clipper[], slack = 1): string | undefined {
  const ring = {
    left: border.left - reach.left,
    top: border.top - reach.top,
    right: border.right + reach.right,
    bottom: border.bottom + reach.bottom,
  };
  for (const c of clippers) {
    const past: [string, number][] = [];
    if (c.x) past.push(["left", c.box.left - ring.left], ["right", ring.right - c.box.right]);
    if (c.y) past.push(["top", c.box.top - ring.top], ["bottom", ring.bottom - c.box.bottom]);
    const [side, by] = past.reduce((a, b) => (b[1] > a[1] ? b : a), ["", 0] as [string, number]);
    if (by > slack) return `${c.name} at its ${side} edge, by ${Math.round(by)} px`;
  }
  return undefined;
}

/** One part that can show a focus ring: its style focused and at rest, its box, and the boxes that clip it. */
export interface FocusPart {
  name: string;
  focused: RingStyle;
  resting: RingStyle;
  box: Box;
  clippers: readonly Clipper[];
}

/**
 * Whether a Tab stop shows a ring: some part draws a layer when focused that it
 * doesn't at rest, in a colour that shows, and no box round it cuts that ring off.
 */
export function focusVerdict(parts: readonly FocusPart[]): { ring: true } | { ring: false; why: string } {
  const cuts: string[] = [];
  for (const part of parts) {
    const added = ringAdded(part.focused, part.resting);
    if (added.length === 0) continue;
    const reach = added.reduce(
      (r, l) => ({
        left: Math.max(r.left, l.reach.left),
        top: Math.max(r.top, l.reach.top),
        right: Math.max(r.right, l.reach.right),
        bottom: Math.max(r.bottom, l.reach.bottom),
      }),
      { left: -Infinity, top: -Infinity, right: -Infinity, bottom: -Infinity },
    );
    const by = ringCutBy(part.box, reach, part.clippers);
    if (!by) return { ring: true };
    cuts.push(`has its ring, on ${part.name}, cut off by ${by}`);
  }
  if (cuts.length > 0) return { ring: false, why: cuts[0] ?? "" };
  return { ring: false, why: "shows no focus ring" };
}

/** A box round some text that clips or scrolls, along the axes it does. */
export interface TextClipper {
  name: string;
  box: Box;
  clipX: boolean;
  clipY: boolean;
  scrollX: boolean;
  scrollY: boolean;
  /** It ends what it cuts with an ellipsis or a line clamp. */
  truncated: boolean;
}

/** Each line's glyphs, cut to what a box shows of them along the axes given; a line it shows none of is gone. */
export function clampLines(lines: readonly Box[], box: Box, x: boolean, y: boolean): Box[] {
  return lines
    .map((l) => ({
      left: x ? Math.max(l.left, box.left) : l.left,
      right: x ? Math.min(l.right, box.right) : l.right,
      top: y ? Math.max(l.top, box.top) : l.top,
      bottom: y ? Math.min(l.bottom, box.bottom) : l.bottom,
    }))
    .filter((l) => l.right - l.left >= 1 && l.bottom - l.top >= 1);
}

/**
 * What cuts a text's lines, walking out from the text: a box that clips cuts what's
 * past it, unless it truncates a machine name, which shows what's inside it; a box
 * that scrolls shows what's inside it by scrolling, and the boxes round it go on to
 * clip that. Lines a scroller shows nothing of aren't on the screen.
 */
export function textCut(
  lines: readonly Box[],
  chain: readonly TextClipper[],
  machine: boolean,
): { cut: "horizontal" | "vertical"; by: string; truncated: boolean } | undefined {
  let shown: Box[] = [...lines];
  for (const c of chain) {
    if (shown.length === 0) return undefined;
    if (c.clipX || c.clipY) {
      let cut: "horizontal" | "vertical" | "" = "";
      for (const line of shown) {
        if (c.clipX && (line.left < c.box.left - 1 || line.right > c.box.right + 1)) cut = "horizontal";
        if (c.clipY && (line.top < c.box.top - 1 || line.bottom > c.box.bottom + 1)) cut = cut || "vertical";
        if (cut) break;
      }
      if (cut) {
        if (!(c.truncated && machine)) return { cut, by: c.name, truncated: c.truncated };
        shown = clampLines(shown, c.box, c.clipX, c.clipY);
      }
    }
    if (c.scrollX || c.scrollY) shown = clampLines(shown, c.box, c.scrollX || c.clipX, c.scrollY || c.clipY);
  }
  return undefined;
}

/** A visible text the English check reads, and where it is. */
export interface TextRow {
  text: string;
  where: string;
  /** Inside an element that shows the control plane's own text, such as a change's summary. */
  inServerText?: boolean;
  /** Inside an element whose text is a name, such as a heading or a plan's resource name. */
  inName?: boolean;
}

/** What a screen may show in Latin script. */
export interface EnglishRules {
  /** Product and protocol names, and a flow's own fixtures: allowed anywhere. */
  allow: readonly string[];
  /** Names the control plane holds: one of several words anywhere, a one-word one only inside a name. */
  names?: readonly string[];
  /** The control plane's own strings deferred to #402, with typed placeholders. */
  deferred?: readonly string[];
}

const escapeRegExp = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
/** Whole words only: an allowed "IP" leaves "SHIP" alone. */
const edge = (c: string) => (/\w/.test(c) ? "\\b" : "");
const exactly = (s: string) => new RegExp(`${edge(s[0] ?? "")}${escapeRegExp(s)}${edge(s.at(-1) ?? "")}`, "g");
const PLACEHOLDERS: Readonly<Record<string, string>> = {
  "\\{commit\\}": "[0-9a-f]{7,40}",
  "\\{version\\}": "v?\\d+(?:\\.\\d+){1,3}(?:-[\\w.]+)?",
  "\\{n\\}": "\\d+",
  "\\{name\\}": "[\\w.@-]+",
  "\\{text\\}": ".+?",
};
/** A deferred string with a typed placeholder, which a text may go on past. */
const templated = (s: string) => /\{(commit|version|n|name|text)\}/.test(s);
/** Chinese, which says a text is a translated message, so a name in it is a value the message was given. */
const CHINESE = /[㐀-鿿]/;
const source = (s: string) => {
  let out = escapeRegExp(s);
  for (const [from, to] of Object.entries(PLACEHOLDERS)) out = out.replaceAll(from, to);
  return out;
};

/**
 * The English words left in a text once what it may show is taken out, in this
 * order: the deferred strings (anywhere inside the control plane's own text; else
 * only as the whole text, or its start for a templated one), names of several
 * words, then addresses and code, then one-word names, so a name inside a path
 * leaves no half of it. A one-word held name clears only inside a name, or in a
 * translated sentence, where it can only be the value the sentence was given: an
 * untranslated label is English through and through.
 */
export function strayEnglish(row: TextRow, rules: EnglishRules): string[] {
  const deferred = (rules.deferred ?? []).filter(Boolean);
  const held = (rules.names ?? []).filter(Boolean);
  const longestFirst = (list: readonly string[]) => [...new Set(list)].sort((a, b) => b.length - a.length);
  const allowed = longestFirst(rules.allow.filter(Boolean));
  const several = longestFirst([...allowed, ...held].filter((n) => /\s/.test(n)));
  const named = row.inName || CHINESE.test(row.text);
  const oneWord = longestFirst([...allowed.filter((n) => !/\s/.test(n)), ...(named ? held : [])]).filter(
    (n) => !/\s/.test(n),
  );

  let stripped = row.text.trim();
  for (const s of deferred) {
    const src = source(s);
    if (row.inServerText) {
      stripped = stripped.replace(new RegExp(`${edge(s[0] ?? "")}${src}${edge(s.at(-1) ?? "")}`, "g"), " ");
    } else if (new RegExp(`^${src}$`).test(stripped)) {
      stripped = " ";
    } else if (templated(s)) {
      stripped = stripped.replace(new RegExp(`^${src}${edge(s.at(-1) ?? "")}`), " ");
    }
  }
  for (const name of several) stripped = stripped.replace(exactly(name), " ");
  // Addresses and code: URLs, email addresses, image references, domains, paths,
  // dotfiles, commit hashes, versions, environment keys, ids, revisions and numbers
  // with units.
  stripped = stripped
    .replace(/https?:\/\/\S*/gi, " ")
    .replace(/\blocalhost(?::\d+)?\b/g, " ")
    .replace(/\b[\w.+-]+@[\w.-]+\.[a-z]{2,}\b/gi, " ")
    .replace(/\b[a-z0-9][a-z0-9._/-]*:[0-9a-z][0-9a-z._-]*\b/gi, " ")
    .replace(/(?:^|\s)~?\/[\w.\-/]+/g, " ")
    .replace(/\b[a-z0-9-]+(?:\.[a-z0-9-]+)+(?::\d+)?(?:\/\S*)?\b/gi, " ")
    .replace(/\b[a-z0-9_-]+\/[a-z0-9._-]+\b/gi, " ")
    .replace(/(?:^|\s)\.\w[\w.-]*/g, " ")
    .replace(/\b[0-9a-f]{7,64}\b/gi, " ")
    .replace(/\bv?\d+\.\d+(?:\.\d+)?(?:-[a-z0-9.-]+)?\b/gi, " ")
    .replace(/\b[A-Z][A-Z0-9]*_[A-Z0-9_]+\b/g, " ")
    .replace(/\b(?:chg|srv|svc|env|prj|usr|tok|alt|rul|bak|vol|dom)_[a-z0-9]+\b/gi, " ")
    .replace(/\br\d+\b/g, " ")
    .replace(/\b\d+(?:\.\d+)?(?:ms|s|min|h|d|k|M|G|KB|MB|GB|TB|KiB|MiB|GiB|TiB|B|px|%)(?![A-Za-z0-9])/g, " ");
  for (const name of oneWord) stripped = stripped.replace(exactly(name), " ");
  return stripped.match(/[A-Za-z][A-Za-z0-9_'’-]*[A-Za-z0-9]/g) ?? [];
}
