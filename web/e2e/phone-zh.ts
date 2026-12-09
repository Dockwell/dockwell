// SPDX-License-Identifier: AGPL-3.0-only

// Shared phone and zh-CN checks for e2e flows.
//
// Switches a flow into zh-CN at 360 and 390 px (and restores the locale and the
// viewport after) and checks a screen for:
//   1. Nothing wider than the viewport.
//   2. No text clipped by any box that clips it, and no text over other text.
//   3. Every control a finger can tap gets 44 by 44 CSS px of its own, found by
//      tapping (elementFromPoint), so a hit area that takes no taps, is clipped, or
//      reaches over a neighbour doesn't count, and one that covers a neighbour's
//      edge fails.
//   4. A focus ring on every Tab stop of the screen's main content (or its top
//      sheet): focus has to draw something in a colour that shows, which no box
//      round it cuts off.
//   5. No English in visible text other than names, addresses, code and the exact
//      control-plane strings a flow lists as deferred to #402.
//   6. Screenshots of each state when SHOTS / --shots / PHONE_ZH_SHOTS is set,
//      taken before the Tab probe, so they show no keyboard rings.
//
// phone-zh-rules.ts holds what each check decides by, tested on its own.
//
// phone-zh-selftest.ts plants each kind of bug on a page and shows every check fails
// on it, and passes on a clean page; the flow runs it first.

import { mkdir } from "node:fs/promises";
import { join, resolve } from "node:path";

import type { Page } from "playwright-core";

import {
  type FocusPart,
  focusVerdict,
  strayEnglish,
  type TextClipper,
  type TextRow,
  textCut,
} from "./phone-zh-rules.ts";
import { atWidth, LONG_HOSTNAME, pastTheEdge, shellFits } from "./sheets.ts";

/** Phone widths covered by the launch checks, with standard portrait heights. */
export const PHONE_VIEWPORTS = [
  { width: 360, height: 780 },
  { width: 390, height: 844 },
] as const;

export type PhoneWidth = (typeof PHONE_VIEWPORTS)[number]["width"];

export interface PhoneZhIssue {
  screen: string;
  width: number;
  kind: "overflow" | "clipped" | "overlap" | "touch-target" | "focus" | "english";
  detail: string;
}

export interface CheckPhoneOptions {
  /**
   * Names, addresses and code this screen shows, as they're written: an app's or a
   * server's name, a commit message, a fixture's label. Each is taken out of the text
   * whole, before the English check reads it.
   */
  allow?: readonly string[];
  /**
   * Names the control plane holds, which earlier flows gave: apps, servers, volumes
   * and the rest. One of several words is taken out anywhere; a one-word one only
   * inside an element that shows a name (NAME_TEXT), so a volume named "data"
   * doesn't let an untranslated "data" label through.
   */
  names?: readonly string[];
  /**
   * Exact control-plane strings this screen shows in English until #402 translates
   * them, as the flow's itemised list gives them for this screen. A part that changes
   * from run to run is a typed placeholder: {commit} a short commit hash, {version} a
   * version, {n} a number, {name} a name with no spaces, {text} any text, such as a
   * quoted build step. Each is taken out anywhere inside an element that shows the
   * control plane's own text (SERVER_TEXT), and elsewhere only as a text's whole, or
   * its start for one with a placeholder.
   */
  deferred?: readonly string[];
  /** Widths to inspect; defaults to both 360 and 390 px. */
  widths?: readonly PhoneWidth[];
  /** Save screenshots through the runner's shoot() when provided. */
  shoot?: (page: Page, name: string) => Promise<void>;
  /** Optional directory for direct phone-zh screenshots (overrides env PHONE_ZH_SHOTS). */
  shotsDir?: string;
  /** Skip the Tab probe on a screen where Tab would act, such as the command bar's list. */
  skipFocus?: boolean;
  /** The most Tab stops the focus probe visits; 30 by default. */
  focusSteps?: number;
  /**
   * When provided, collect findings into this array instead of throwing,
   * so an audit pass can inspect every screen and state in one run.
   */
  collect?: PhoneZhIssue[];
}

/**
 * Product, protocol and format names that stay in Latin script in a Simplified
 * Chinese interface, and the e2e fixtures' own names. Ordinary English words don't
 * belong here: a flow lists the names its screens show.
 */
export const DEFAULT_LATIN_ALLOWLIST: readonly string[] = [
  // Products and projects
  "Dockwell",
  "Docker",
  "Docker Compose",
  "Compose",
  "Dockerfile",
  "BuildKit",
  "Railpack",
  "Git",
  "GitHub",
  "GitLab",
  "Bitbucket",
  "Cloudflare",
  "Caddy",
  "Traefik",
  "Nginx",
  "Linux",
  "Ubuntu",
  "Debian",
  "Alpine",
  "Fedora",
  "CentOS",
  "AlmaLinux",
  "systemd",
  "OpenRC",
  "cgroup v2",
  "cgroup",
  "AppArmor",
  "SELinux",
  "ufw",
  "nftables",
  "iptables",
  "Fail2ban",
  "PostgreSQL",
  "Postgres",
  "MySQL",
  "MariaDB",
  "Redis",
  "Valkey",
  "MongoDB",
  "SQLite",
  "ClickHouse",
  "WordPress",
  "Memos",
  "Ghost",
  "Gitea",
  "Nextcloud",
  "Grafana",
  "Prometheus",
  "Plausible",
  "Umami",
  "Miniflux",
  "Vaultwarden",
  "Uptime Kuma",
  "Webhook",
  "Slack",
  "Discord",
  "Telegram",
  "ntfy",
  "Gotify",
  "Pushover",
  "PagerDuty",
  "MinIO",
  "Touch ID",
  "Face ID",
  "Windows Hello",
  "WebAuthn",
  "Node.js",
  "Python",
  "PHP",
  "Ruby",
  "Java",
  "Bun",
  "Deno",
  "npm",
  "pnpm",
  "Bash",
  "CMS",
  "root",
  "Let's Encrypt",
  "Chrome",
  "Chromium",
  // Protocols, formats and units
  "HTTP",
  "HTTPS",
  "TCP",
  "UDP",
  "SSH",
  "SFTP",
  "SMTP",
  "IMAP",
  "TLS",
  "STARTTLS",
  "SSL",
  "DNS",
  "IP",
  "IPv4",
  "IPv6",
  "URL",
  "API",
  "CI",
  "CLI",
  "JSON",
  "YAML",
  "TOML",
  "XML",
  "HTML",
  "CSV",
  "ZIP",
  "SQL",
  "UTF-8",
  "LF",
  "CRLF",
  "OIDC",
  "OAuth",
  "SAML",
  "TOTP",
  "UUID",
  "SHA256",
  "PEM",
  "ACME",
  "CNAME",
  "AAAA",
  "TXT",
  "MX",
  "TTL",
  "CIDR",
  "VPN",
  "CPU",
  "vCPU",
  "GPU",
  "RAM",
  "IO",
  "PID",
  "UID",
  "GID",
  "ID",
  "VPS",
  "KB",
  "MB",
  "GB",
  "TB",
  "KiB",
  "MiB",
  "GiB",
  "TiB",
  "ms",
  "S3",
  "R2",
  "B2",
  // The e2e fixtures' people, addresses and the control server's name
  "Mira Chen",
  "example.com",
  LONG_HOSTNAME,
];

/** Elements whose text is code, a path or a machine name, which the English check skips whole. */
const MACHINE_TEXT =
  'code, pre, kbd, samp, [translate="no"], .is-machine, .files-entry-name, .files-viewer-name, .files-tree-name, .files-crumb-here, .dw-digest-hash, .build-log-text, .apps-phone-name, .apps-phone-image, .apps-name, .apps-image, .servers-phone-name, .servers-phone-chosen-name, .new-app-entry-name, .catalog-icon';

/**
 * Elements that show the control plane's own words as it wrote them, read whole, where
 * a deferred string may sit anywhere: a plan's summary under its title, a change an
 * incident lists, and how long a resolved alert lasted beside its rule's title.
 */
export const SERVER_TEXT = ".plan-sheet .dw-sheet-sub, .incident-changes a, .alerts-resolved-meta";

/**
 * Elements whose text is a name, where a one-word name the control plane holds may
 * show: headings, a reference to a thing Dockwell keeps (RefLink, always how the
 * panel names one), a plan's resource, and the control plane's own words, which name
 * what they're about. A name elsewhere is marked translate="no", as no translation
 * should touch it.
 */
export const NAME_TEXT = `h1, h2, h3, h4, .dw-ref, .dw-ref-plain, .dw-plan-name, ${SERVER_TEXT}`;

/** Waits for fonts, sheet transitions, and two animation frames so layout measurements have settled. */
export async function settled(page: Page): Promise<void> {
  await shellFits(page);
  await page
    .waitForFunction(() => document.querySelectorAll(".dw-sheet-layer.is-leaving").length === 0, undefined, {
      timeout: 3_000,
    })
    .catch(() => {});
  await page.evaluate(async () => {
    await document.fonts.ready;
    const anims = document.getAnimations().filter((a) => {
      const eff = a.effect as KeyframeEffect | null;
      const timing = eff?.getTiming();
      return timing && timing.iterations !== Number.POSITIVE_INFINITY;
    });
    await Promise.race([Promise.allSettled(anims.map((a) => a.finished)), new Promise((r) => setTimeout(r, 400))]);
    await new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done())));
  });
}

/**
 * Takes focus off a control that shows a keyboard ring, for a shot, as a person on a
 * phone wouldn't see one; a field keeps its focus, which shows to a finger too.
 * Returns whether there's focus to put back.
 */
async function setRingAside(page: Page): Promise<boolean> {
  return page.evaluate(() => {
    const el = document.activeElement as HTMLElement | null;
    if (!el || el === document.body || !el.matches(":focus-visible")) return false;
    if (el.matches("input:not([type=checkbox], [type=radio], [type=button]), textarea, select, [contenteditable]")) {
      return false;
    }
    el.dataset["phoneZhRingAside"] = "1";
    el.blur();
    return true;
  });
}

/** Puts back focus setRingAside took. */
async function putRingBack(page: Page): Promise<void> {
  await page.evaluate(() => {
    const el = document.querySelector<HTMLElement>('[data-phone-zh-ring-aside="1"]');
    if (!el) return;
    el.removeAttribute("data-phone-zh-ring-aside");
    el.focus({ preventScroll: true });
  });
}

/** Switches the panel's stored locale and reloads so the whole document updates. */
export async function setLocale(page: Page, locale: "en" | "zh-CN" | null): Promise<void> {
  const prev = await page.evaluate((next) => {
    const was = localStorage.getItem("dockwell.locale");
    if (next === null) localStorage.removeItem("dockwell.locale");
    else localStorage.setItem("dockwell.locale", next);
    return was;
  }, locale);
  const targetLang = locale ?? "en";
  const currentLang = await page.evaluate(() => document.documentElement.lang);
  if (prev !== locale || currentLang !== targetLang) {
    await page.reload({ waitUntil: "domcontentloaded" });
    await page.waitForFunction((lang) => document.documentElement.lang === lang, targetLang, { timeout: 15_000 });
    await settled(page);
  }
}

/**
 * Runs a callback with the panel switched to zh-CN at phone width (default 390x844),
 * then restores the previous locale and viewport even if the callback throws.
 */
export async function withPhoneZh<T>(
  page: Page,
  fn: (ctx: {
    check: (screen: string, opts?: CheckPhoneOptions) => Promise<PhoneZhIssue[]>;
    atPhone: (width: PhoneWidth) => Promise<void>;
  }) => Promise<T>,
  defaults: CheckPhoneOptions = {},
): Promise<T> {
  const prevViewport = page.viewportSize();
  const prevLocale = await page.evaluate(() => {
    try {
      return localStorage.getItem("dockwell.locale");
    } catch {
      return null;
    }
  });
  await setLocale(page, "zh-CN");
  await atWidth(page, { width: 390, height: 844 });
  try {
    return await fn({
      atPhone: async (width: PhoneWidth) => {
        const vp = PHONE_VIEWPORTS.find((v) => v.width === width) ?? PHONE_VIEWPORTS[1];
        await atWidth(page, vp);
        await settled(page);
      },
      check: (screen, opts = {}) =>
        checkPhoneZh(page, screen, {
          ...defaults,
          ...opts,
          allow: [...(defaults.allow ?? []), ...(opts.allow ?? [])],
          names: [...(defaults.names ?? []), ...(opts.names ?? [])],
          deferred: [...(defaults.deferred ?? []), ...(opts.deferred ?? [])],
        }),
    });
  } finally {
    if (prevViewport) await atWidth(page, prevViewport).catch(() => {});
    await setLocale(page, prevLocale === "zh-CN" || prevLocale === "en" ? prevLocale : null).catch(() => {});
  }
}

/**
 * Runs all phone + zh-CN checks on the current screen at 360 and 390 px, saves
 * screenshots when enabled, and restores the viewport width that was active on entry.
 */
export async function checkPhoneZh(
  page: Page,
  screen: string,
  options: CheckPhoneOptions = {},
): Promise<PhoneZhIssue[]> {
  const widths = options.widths ?? ([360, 390] as const);
  const startViewport = page.viewportSize();
  const issues: PhoneZhIssue[] = [];
  const shotsDir = options.shotsDir ?? process.env["PHONE_ZH_SHOTS"];

  try {
    for (const width of widths) {
      const vp = PHONE_VIEWPORTS.find((v) => v.width === width) ?? { width, height: 844 };
      await atWidth(page, vp);
      await settled(page);

      // 1. Horizontal overflow
      const overflow = await checkNoOverflow(page);
      if (overflow) issues.push({ screen, width, kind: "overflow", detail: overflow });

      // 2. Clipped or overlapping text
      const textIssues = await checkTextLayout(page);
      for (const item of textIssues) issues.push({ screen, width, kind: item.kind, detail: item.detail });

      // 3. Touch targets, by tapping
      const targets = await checkTouchTargets(page);
      for (const item of targets) issues.push({ screen, width, kind: item.kind, detail: item.detail });

      // 6. Screenshots, before the Tab probe leaves a keyboard ring on the page, and with no ring
      // an earlier screen's probe left, as one a screen focuses itself shows only to a keyboard.
      const ringSetAside = shotsDir || (options.shoot && width === widths.at(-1)) ? await setRingAside(page) : false;
      if (shotsDir) {
        const dir = resolve(shotsDir);
        await mkdir(dir, { recursive: true });
        const hasModal = await page.evaluate(() => {
          const els = document.querySelectorAll('.dw-cmd-layer, .dw-sheet-layer:not(.is-leaving), [role="dialog"]');
          return [...els].some((el) => {
            const st = getComputedStyle(el);
            return st.display !== "none" && st.visibility !== "hidden" && Number.parseFloat(st.opacity) > 0;
          });
        });
        await page.screenshot({ path: join(dir, `${screen}-${width}.png`), fullPage: !hasModal });
      }
      if (options.shoot && width === widths.at(-1)) await options.shoot(page, `phone-zh-${screen}`);
      if (ringSetAside) await putRingBack(page);

      // 4. A focus ring on every Tab stop
      if (!options.skipFocus) {
        const focusProblems = await checkKeyboardFocus(page, options.focusSteps ?? 30);
        for (const detail of focusProblems) issues.push({ screen, width, kind: "focus", detail });
      }

      // 5. Stray English in visible text
      const english = await checkChineseText(page, options.allow ?? [], options.deferred ?? [], options.names ?? []);
      for (const detail of english) issues.push({ screen, width, kind: "english", detail });
    }
  } finally {
    if (startViewport) {
      await atWidth(page, startViewport);
      await settled(page);
    }
  }

  if (options.collect) {
    options.collect.push(...issues);
    return issues;
  }
  if (issues.length > 0) {
    const summary = issues.map((i) => `  [${i.width}px ${i.kind}] ${i.detail}`).join("\n");
    throw new Error(`phone-zh check failed on "${screen}":\n${summary}`);
  }
  return issues;
}

/**
 * The boxes a page or a sheet scrolls its content in, which scroll up and down: what
 * they make a person pan sideways to read is cut off as surely as what the screen's
 * edge cuts. A row designed to scroll sideways, such as chips or a wide table, isn't one.
 */
const PAGE_BODY = ".dw-sheet-body, #main, main, .page, .standalone";

/**
 * 1. No element wider than the viewport, no page or sheet body that scrolls sideways,
 * and nothing the page's scroll doesn't count past the screen's edge: a dialog, the
 * command bar, a toast, or anything else fixed to the viewport, such as a bar along
 * its bottom.
 */
export async function checkNoOverflow(page: Page): Promise<string | undefined> {
  const edge = await pastTheEdge(page);
  if (edge.wider > 0) return `page scrolls sideways by ${edge.wider} px: ${edge.what}`;
  const dialogEdge = await page.evaluate((pageBody) => {
    const vw = document.documentElement.clientWidth;
    const shown = (el: Element) => {
      for (let cur: Element | null = el; cur && cur !== document.documentElement; cur = cur.parentElement) {
        const st = getComputedStyle(cur);
        if (st.display === "none" || st.visibility === "hidden" || Number.parseFloat(st.opacity) === 0) return false;
      }
      return true;
    };
    const named = (el: Element) =>
      `${el.tagName.toLowerCase()}${typeof el.className === "string" && el.className.trim() ? `.${el.className.trim().split(/\s+/).slice(0, 3).join(".")}` : ""}`;
    for (const body of document.querySelectorAll(pageBody)) {
      if (!shown(body)) continue;
      const st = getComputedStyle(body);
      if (st.overflowX !== "auto" && st.overflowX !== "scroll") continue;
      const wider = body.scrollWidth - body.clientWidth;
      if (wider <= 1) continue;
      const right = body.getBoundingClientRect().left + body.clientLeft + body.clientWidth;
      // The text that runs past its right edge, which is what a person pans to read.
      const past: string[] = [];
      const walker = document.createTreeWalker(body, NodeFilter.SHOW_TEXT);
      for (let node = walker.nextNode(); node && past.length < 2; node = walker.nextNode()) {
        const range = document.createRange();
        range.selectNodeContents(node);
        if (range.getBoundingClientRect().right > right + 1 && node.parentElement) {
          past.push(`"${(node.textContent ?? "").trim().slice(0, 40)}" in ${named(node.parentElement)}`);
        }
      }
      return `${named(body)} scrolls sideways by ${wider} px${past.length ? `: ${past.join(", ")}` : ""}`;
    }
    const fixed = [...document.querySelectorAll("body *")].filter((el) => getComputedStyle(el).position === "fixed");
    const layers = new Set([...document.querySelectorAll('[role="dialog"], .dw-cmd, .dw-toast'), ...fixed]);
    for (const d of layers) {
      if (!shown(d)) continue;
      const r = d.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) continue;
      // Wholly off the screen, as a drawer waits, it shows nothing to cut.
      if (r.right <= 0 || r.left >= vw) continue;
      if (r.left < -1 || r.right > vw + 1) {
        return `${d.tagName.toLowerCase()}.${String(d.className).trim().split(/\s+/).join(".")} spans ${Math.round(r.left)}..${Math.round(r.right)} px (viewport ${vw} px)`;
      }
    }
    return undefined;
  }, PAGE_BODY);
  return dialogEdge;
}

/**
 * 2. Text cut off by a box that clips it, measured on the text's own lines against
 * every ancestor whose overflow hides what's past it, so a label in a span inside a
 * clipping button counts. Truncation (an ellipsis or a line clamp) passes only on a
 * machine name: code, a path, an identifier with no Chinese and no spaces. Then text
 * drawn over other text.
 */
export async function checkTextLayout(page: Page): Promise<{ kind: "clipped" | "overlap"; detail: string }[]> {
  const { texts, overlaps } = await page.evaluate((machineText) => {
    const out: { kind: "clipped" | "overlap"; detail: string }[] = [];

    const isHidden = (el: Element | null): boolean => {
      for (let cur = el; cur && cur !== document.documentElement; cur = cur.parentElement) {
        if (cur.tagName === "NOSCRIPT") return true;
        if (cur.hasAttribute("hidden")) return true;
        if (
          cur.parentElement?.tagName === "DETAILS" &&
          !cur.parentElement.hasAttribute("open") &&
          cur.tagName !== "SUMMARY"
        )
          return true;
        if (
          cur.classList.contains("dw-sr") ||
          cur.classList.contains("is-away") ||
          cur.classList.contains("plan-room-held")
        )
          return true;
        const st = getComputedStyle(cur);
        if (st.display === "none" || st.visibility === "hidden" || Number.parseFloat(st.opacity) === 0) return true;
      }
      return false;
    };

    const named = (el: Element) => {
      const cls = typeof el.className === "string" ? el.className.trim().split(/\s+/).filter(Boolean).slice(0, 3) : [];
      return `${el.tagName.toLowerCase()}${cls.map((c) => `.${c}`).join("")}`;
    };

    const layers = [
      ...document.querySelectorAll('.dw-cmd-layer, .dw-sheet-layer:not(.is-leaving), [role="dialog"]'),
    ].filter((el) => !isHidden(el));
    const root: Element = layers.at(-1) ?? document.body;

    const clips = (v: string) => v === "hidden" || v === "clip";
    const scrolls = (v: string) => v === "auto" || v === "scroll";
    const machineName = (el: Element, text: string) =>
      Boolean(el.closest(machineText)) || (!/[㐀-鿿]/.test(text) && /^[\w.@:/+~=-]+$/.test(text));

    // A. Each text's lines, and every box round it that clips or scrolls, out to the page,
    // whose own overflow is the viewport's, as while a sheet holds its scroll.
    const texts: {
      text: string;
      where: string;
      machine: boolean;
      lines: { left: number; top: number; right: number; bottom: number }[];
      chain: {
        name: string;
        box: { left: number; top: number; right: number; bottom: number };
        clipX: boolean;
        clipY: boolean;
        scrollX: boolean;
        scrollY: boolean;
        truncated: boolean;
      }[];
    }[] = [];
    const textWalker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    for (let node = textWalker.nextNode(); node; node = textWalker.nextNode()) {
      const text = (node.textContent ?? "").trim();
      if (!text) continue;
      const el = node.parentElement;
      if (!el || isHidden(el)) continue;
      if (el.closest(".cm-editor, .xterm, svg")) continue;
      const range = document.createRange();
      range.selectNodeContents(node);
      // Each line's glyphs: its width, and an em around its middle, as a line box can be taller than what it draws.
      const em = Number.parseFloat(getComputedStyle(el).fontSize) || 14;
      const lines = [...range.getClientRects()]
        .filter((r) => r.width >= 1 && r.height >= 1)
        .map((r) => {
          const middle = r.top + r.height / 2;
          const half = Math.min(r.height, em) / 2;
          return { left: r.left, right: r.right, top: middle - half, bottom: middle + half };
        });
      if (lines.length === 0) continue;
      const chain: (typeof texts)[number]["chain"] = [];
      for (
        let c: Element | null = el;
        c && c !== document.body && c !== document.documentElement;
        c = c.parentElement
      ) {
        const st = getComputedStyle(c);
        if (st.overflowX === "visible" && st.overflowY === "visible") continue;
        const box = c.getBoundingClientRect();
        const left = box.left + c.clientLeft;
        const top = box.top + c.clientTop;
        chain.push({
          name: named(c),
          box: { left, top, right: left + c.clientWidth, bottom: top + c.clientHeight },
          clipX: clips(st.overflowX),
          clipY: clips(st.overflowY),
          scrollX: scrolls(st.overflowX),
          scrollY: scrolls(st.overflowY),
          truncated: st.textOverflow === "ellipsis" || Boolean(st.webkitLineClamp && st.webkitLineClamp !== "none"),
        });
      }
      if (chain.length > 0) texts.push({ text, where: named(el), machine: machineName(el, text), lines, chain });
    }

    // B. Overlapping text between non-ancestor visible text nodes in the same layer
    interface TextBox {
      el: Element;
      text: string;
      rect: DOMRect;
      fixedAncestor: Element | null;
      scrollAncestor: Element | null;
    }
    const fixedOf = (el: Element): Element | null => {
      for (let c: Element | null = el; c && c !== document.body; c = c.parentElement) {
        const pos = getComputedStyle(c).position;
        if (pos === "fixed" || pos === "sticky") return c;
      }
      return null;
    };
    const scrollOf = (el: Element): Element | null => {
      for (let c: Element | null = el.parentElement; c && c !== document.body; c = c.parentElement) {
        const st = getComputedStyle(c);
        if (
          (st.overflowX === "auto" ||
            st.overflowX === "scroll" ||
            st.overflowY === "auto" ||
            st.overflowY === "scroll") &&
          (c.scrollWidth > c.clientWidth + 2 || c.scrollHeight > c.clientHeight + 2)
        ) {
          return c;
        }
      }
      return null;
    };

    const boxes: TextBox[] = [];
    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const text = (node.textContent ?? "").trim();
      if (!text) continue;
      const el = node.parentElement;
      if (!el || isHidden(el)) continue;
      if (el.closest(".cm-editor, .xterm, svg, .dw-toaster")) continue;
      const range = document.createRange();
      range.selectNodeContents(node);
      const rawRect = range.getBoundingClientRect();
      if (rawRect.width < 2 || rawRect.height < 2) continue;
      // Trimmed to what clipping ancestors show: what they cut off is A's to report.
      let left = rawRect.left;
      let right = rawRect.right;
      let top = rawRect.top;
      let bottom = rawRect.bottom;
      for (let c: Element | null = el; c && c !== document.body; c = c.parentElement) {
        const cst = getComputedStyle(c);
        if (clips(cst.overflowX)) {
          const cr = c.getBoundingClientRect();
          left = Math.max(left, cr.left);
          right = Math.min(right, cr.right);
        }
        if (clips(cst.overflowY)) {
          const cr = c.getBoundingClientRect();
          top = Math.max(top, cr.top);
          bottom = Math.min(bottom, cr.bottom);
        }
      }
      if (right - left < 2 || bottom - top < 2) continue;
      const rect = new DOMRect(left, top, right - left, bottom - top);
      // Ignore text scrolled outside its scrolling container
      const sc = scrollOf(el);
      if (sc) {
        const sr = sc.getBoundingClientRect();
        if (
          rect.right <= sr.left + 1 ||
          rect.left >= sr.right - 1 ||
          rect.bottom <= sr.top + 1 ||
          rect.top >= sr.bottom - 1
        )
          continue;
      }
      boxes.push({ el, text, rect, fixedAncestor: fixedOf(el), scrollAncestor: sc });
    }

    const seenOverlap = new Set<string>();
    for (let i = 0; i < boxes.length && out.length < 25; i++) {
      const a = boxes[i];
      if (!a) continue;
      for (let j = i + 1; j < boxes.length; j++) {
        const b = boxes[j];
        if (!b) continue;
        if (a.el === b.el || a.el.contains(b.el) || b.el.contains(a.el)) continue;
        if (a.fixedAncestor !== b.fixedAncestor) continue;
        if (a.scrollAncestor !== b.scrollAncestor) continue;
        // Inline siblings in one block share a text flow.
        const aInline = getComputedStyle(a.el).display.startsWith("inline");
        const bInline = getComputedStyle(b.el).display.startsWith("inline");
        if (aInline && bInline && a.el.parentElement === b.el.parentElement) continue;

        const overlapX = Math.min(a.rect.right, b.rect.right) - Math.max(a.rect.left, b.rect.left);
        const overlapY = Math.min(a.rect.bottom, b.rect.bottom) - Math.max(a.rect.top, b.rect.top);
        if (overlapX > 3 && overlapY > 3) {
          const key = `${named(a.el)}|${named(b.el)}|${a.text.slice(0, 16)}|${b.text.slice(0, 16)}`;
          if (!seenOverlap.has(key)) {
            seenOverlap.add(key);
            out.push({
              kind: "overlap",
              detail: `"${a.text.slice(0, 24)}" (${named(a.el)}) overlaps "${b.text.slice(0, 24)}" (${named(b.el)}) by ${Math.round(overlapX)}x${Math.round(overlapY)} px`,
            });
          }
        }
      }
    }

    return { texts, overlaps: out };
  }, MACHINE_TEXT);

  // A box that clips cuts what's past it; one that scrolls shows only what's inside it,
  // and the boxes round it go on to clip that.
  const out: { kind: "clipped" | "overlap"; detail: string }[] = [];
  const seenClipped = new Set<string>();
  for (const { text, where, machine, lines, chain } of texts) {
    const cut = textCut(lines, chain satisfies readonly TextClipper[], machine);
    if (!cut) continue;
    const key = `${cut.by}:${text.slice(0, 24)}`;
    if (seenClipped.has(key)) continue;
    seenClipped.add(key);
    out.push({
      kind: "clipped",
      detail: `${cut.cut} clip of "${text.slice(0, 40)}" (${where}) by ${cut.by}${cut.truncated ? " (truncated prose)" : ""}`,
    });
  }
  return [...out, ...overlaps].slice(0, 15);
}

/**
 * 3. Every control a finger can tap has 44 by 44 CSS px of its own, and no control's
 * hit area covers another's edge. Both are found by tapping: elementFromPoint along
 * lines through the control's middle says how far its hit area reaches (so a
 * pseudo-element that takes no pointer events, or that an ancestor clips, adds
 * nothing), and at points just inside its edges says whether a neighbour takes the
 * tap. A link inside a sentence (a paragraph or a callout's text) is exempt from the
 * size, as WCAG 2.5.8 allows, but not from the edges. Each control is scrolled into
 * view to be tapped; the page's scroll positions are put back after.
 */
export async function checkTouchTargets(page: Page): Promise<{ kind: "touch-target" | "overlap"; detail: string }[]> {
  return page.evaluate(() => {
    const MIN = 44;
    const out: { kind: "touch-target" | "overlap"; detail: string }[] = [];

    const isHidden = (el: Element | null): boolean => {
      for (let cur = el; cur && cur !== document.documentElement; cur = cur.parentElement) {
        if (cur.tagName === "NOSCRIPT") return true;
        if (cur.hasAttribute("hidden")) return true;
        if (
          cur.parentElement?.tagName === "DETAILS" &&
          !cur.parentElement.hasAttribute("open") &&
          cur.tagName !== "SUMMARY"
        )
          return true;
        if (
          cur.classList.contains("dw-sr") ||
          cur.classList.contains("is-away") ||
          cur.classList.contains("plan-room-held")
        )
          return true;
        const st = getComputedStyle(cur);
        if (st.display === "none" || st.visibility === "hidden" || Number.parseFloat(st.opacity) === 0) return true;
      }
      return false;
    };

    const named = (el: Element) => {
      const cls = typeof el.className === "string" ? el.className.trim().split(/\s+/).filter(Boolean).slice(0, 3) : [];
      const label = (el.getAttribute("aria-label") || el.textContent || "").trim().replace(/\s+/g, " ").slice(0, 28);
      return `${el.tagName.toLowerCase()}${cls.map((c) => `.${c}`).join("")}${label ? ` "${label}"` : ""}`;
    };

    const layers = [
      ...document.querySelectorAll('.dw-cmd-layer, .dw-sheet-layer:not(.is-leaving), [role="dialog"]'),
    ].filter((el) => !isHidden(el));
    const root: Element = layers.at(-1) ?? document.body;

    const CONTROL = [
      "button",
      "a[href]",
      'input:not([type="hidden"])',
      "select",
      "textarea",
      "summary",
      '[role="button"]',
      '[role="link"]',
      '[role="menuitem"]',
      '[role="tab"]',
      '[role="radio"]',
      '[role="checkbox"]',
      '[role="switch"]',
      '[role="option"]',
    ].join(", ");

    /** The control a tap on node reaches: the nearest control, or the one a label stands for. */
    const controlOf = (node: Element | null): Element | null => {
      for (let cur = node; cur && cur !== document.documentElement; cur = cur.parentElement) {
        if (cur.matches(CONTROL)) return cur;
        if (cur.tagName === "LABEL") {
          const control = (cur as HTMLLabelElement).control;
          if (control) return control;
        }
      }
      return null;
    };

    const fixedOf = (el: Element | null): Element | null => {
      for (let c = el; c && c !== document.documentElement; c = c.parentElement) {
        const pos = getComputedStyle(c).position;
        if (pos === "fixed" || pos === "sticky") return c;
      }
      return null;
    };

    /**
     * What a tap at x, y does for el: lands on it, on another control, on nothing, or
     * under a layer it isn't in. Along an axis, a wrapper whose edges hug el's within
     * 2 px on that axis, as a field's 1 px border does, and that holds no other control, is el's.
     */
    const tap = (el: Element, x: number, y: number, axis?: "x" | "y"): "self" | "covered" | "none" | Element => {
      if (x < 0 || y < 0 || x >= innerWidth || y >= innerHeight) return "covered";
      const hit = document.elementFromPoint(x, y);
      if (!hit) return "none";
      const control = controlOf(hit);
      if (control === el) return "self";
      if (control && (control.contains(el) || el.contains(control))) return "self";
      if (!control) {
        if (axis && hit.contains(el) && hit.querySelectorAll(CONTROL).length === 1) {
          const h = hit.getBoundingClientRect();
          const r = el.getBoundingClientRect();
          const hugs =
            axis === "y"
              ? r.top - h.top <= 2 && h.bottom - r.bottom <= 2
              : r.left - h.left <= 2 && h.right - r.right <= 2;
          if (hugs) return "self";
        }
        const layer = fixedOf(hit);
        if (layer && !layer.contains(el)) return "covered";
        return "none";
      }
      const layer = fixedOf(control);
      if (layer && !layer.contains(el)) return "covered";
      return control;
    };

    /** How far el's hit area runs along one line through (x, y), and whether a layer covered part of it. */
    const run = (el: Element, x: number, y: number, dx: number, dy: number) => {
      let covered = false;
      let length = 1;
      for (const dir of [-1, 1]) {
        for (let step = 1; step <= 80 && length < MIN; step++) {
          const got = tap(el, x + dir * dx * step, y + dy * dir * step, dx ? "x" : "y");
          if (got === "covered") {
            covered = true;
            break;
          }
          if (got !== "self") break;
          length++;
        }
      }
      return { length, covered };
    };

    /** Whether all of el is in view: in the viewport, and inside every box that clips or scrolls it. */
    const shown = (el: Element) => {
      const r = el.getBoundingClientRect();
      if (r.top < -1 || r.left < -1 || r.bottom > innerHeight + 1 || r.right > innerWidth + 1) return false;
      for (let c = el.parentElement; c && c !== document.body && c !== document.documentElement; c = c.parentElement) {
        const st = getComputedStyle(c);
        if (st.overflowX === "visible" && st.overflowY === "visible") continue;
        const box = c.getBoundingClientRect();
        const left = box.left + c.clientLeft;
        const top = box.top + c.clientTop;
        if (
          r.left < left - 1 ||
          r.top < top - 1 ||
          r.right > left + c.clientWidth + 1 ||
          r.bottom > top + c.clientHeight + 1
        ) {
          return false;
        }
      }
      return true;
    };

    const inSentence = (el: Element) =>
      el.tagName === "A" &&
      getComputedStyle(el).display === "inline" &&
      Boolean(el.closest("p, .dw-callout-text, .dw-callout-body, .dw-field-hint"));

    // Where everything was scrolled, to put it back.
    const scrolled: { el: Element; top: number; left: number }[] = [];
    for (const el of document.querySelectorAll("*")) {
      if (el.scrollTop || el.scrollLeft) scrolled.push({ el, top: el.scrollTop, left: el.scrollLeft });
    }
    const winX = scrollX;
    const winY = scrollY;

    const seen = new Set<string>();
    try {
      for (const el of root.querySelectorAll(CONTROL)) {
        if (out.length >= 20) break;
        if (isHidden(el)) continue;
        if (el.closest(".cm-editor, .xterm")) continue;
        if (el.classList.contains("shell-skip")) continue;
        if ((el as HTMLButtonElement).disabled || el.getAttribute("aria-disabled") === "true") continue;
        // An input a label stands in for, such as a card's hidden radio, is tapped through its label.
        const st = getComputedStyle(el);
        if (st.pointerEvents === "none" && el.tagName === "INPUT" && (el as HTMLInputElement).labels?.length) continue;
        if (el.getBoundingClientRect().width === 0 || el.getBoundingClientRect().height === 0) continue;
        if (!shown(el)) {
          el.scrollIntoView({ block: "center", inline: "center", behavior: "instant" });
          // Taller or wider than the box it scrolls in: nothing can say where a finger lands.
          if (!shown(el)) continue;
        }
        // The line box an inline link wraps over is its widest line.
        const lines = [...el.getClientRects()].filter((r) => r.width > 0 && r.height > 0);
        const main = lines.reduce(
          (a, b) => (b.width * b.height > a.width * a.height ? b : a),
          lines[0] ?? el.getBoundingClientRect(),
        );
        const cx = main.left + main.width / 2;
        const cy = main.top + main.height / 2;
        const centre = tap(el, cx, cy);
        if (centre === "covered") continue;
        const what = named(el);

        // A neighbour's hit area over this one's edges: points just inside each edge, kept
        // clear of rounded corners, which take no taps of their own.
        if (main.width >= 4 && main.height >= 4) {
          const radius = Math.min(
            Number.parseFloat(getComputedStyle(el).borderTopLeftRadius) || 0,
            main.width / 2,
            main.height / 2,
          );
          const inset = Math.max(1, radius);
          const along = (from: number, to: number) => [from + inset, (from + to) / 2, to - inset];
          const points: [number, number][] = [
            ...along(main.left, main.right).flatMap((x): [number, number][] => [
              [x, main.top + 1],
              [x, main.bottom - 1],
            ]),
            ...along(main.top, main.bottom).flatMap((y): [number, number][] => [
              [main.left + 1, y],
              [main.right - 1, y],
            ]),
          ];
          for (const [x, y] of points) {
            const got = tap(el, x, y);
            if (!(got instanceof Element)) continue;
            const key = `o:${what}:${named(got)}`;
            if (!seen.has(key)) {
              seen.add(key);
              const hit = document.elementFromPoint(x, y);
              out.push({
                kind: "overlap",
                detail: `a tap at the edge of ${what} (${Math.round(x - main.left)}, ${Math.round(y - main.top)} in its ${Math.round(main.width)}x${Math.round(main.height)} box) lands on ${named(got)}${hit && hit !== got ? ` (through ${named(hit)})` : ""}, whose hit area covers it`,
              });
            }
            break;
          }
        }

        if (inSentence(el)) continue;
        if (centre !== "self") {
          const key = `n:${what}`;
          if (!seen.has(key)) {
            seen.add(key);
            out.push({
              kind: "touch-target",
              detail: `a tap in the middle of ${what} lands on ${centre === "none" ? "nothing" : named(centre)}`,
            });
          }
          continue;
        }
        const across = run(el, cx, cy, 1, 0);
        const down = run(el, cx, cy, 0, 1);
        if (across.covered || down.covered) continue;
        if (across.length < MIN || down.length < MIN) {
          const key = `s:${what}`;
          if (!seen.has(key)) {
            seen.add(key);
            out.push({
              kind: "touch-target",
              detail: `${what} takes taps over ${across.length}x${down.length} px (< 44x44)`,
            });
          }
        }
      }
    } finally {
      for (const { el, top, left } of scrolled) {
        el.scrollTop = top;
        el.scrollLeft = left;
      }
      for (const el of document.querySelectorAll("*")) {
        if ((el.scrollTop || el.scrollLeft) && !scrolled.some((s) => s.el === el)) {
          el.scrollTop = 0;
          el.scrollLeft = 0;
        }
      }
      scrollTo({ left: winX, top: winY, behavior: "instant" });
    }
    return out;
  });
}

/**
 * 4. Tab through the screen's main content (or its top sheet), up to a cap, and at
 * each stop compare the focused style with the unfocused one: focus has to add an
 * outline or a box-shadow in a colour that shows, on the control, an ancestor that
 * holds it, its cells or its pseudo-elements, and no box round that part that clips
 * or scrolls may cut the ring off. A resting shadow alone isn't a ring, nor is a
 * transparent outline. Focus, and where the page was scrolled, are put back after.
 */
export async function checkKeyboardFocus(page: Page, steps = 30): Promise<string[]> {
  const issues: string[] = [];
  const start = await page.evaluate(() => {
    const active = document.activeElement as HTMLElement | null;
    if (active && active !== document.body && active !== document.documentElement) {
      active.dataset["phoneZhPrevFocus"] = "1";
    }
    const scrolled: [string, number, number][] = [];
    let i = 0;
    for (const el of document.querySelectorAll("*")) {
      if (el.scrollTop || el.scrollLeft) {
        (el as HTMLElement).dataset["phoneZhScroll"] = String(i);
        scrolled.push([String(i), el.scrollTop, el.scrollLeft]);
        i++;
      }
    }
    const layers = [
      ...document.querySelectorAll<HTMLElement>('.dw-cmd-layer, .dw-sheet-layer:not(.is-leaving), [role="dialog"]'),
    ].filter((el) => {
      const st = getComputedStyle(el);
      return st.display !== "none" && st.visibility !== "hidden" && Number.parseFloat(st.opacity) > 0;
    });
    const scope = layers.at(-1) ?? document.querySelector<HTMLElement>("#main, .standalone, main") ?? document.body;
    scope.dataset["phoneZhScope"] = "1";
    const hadTab = scope.hasAttribute("tabindex");
    if (!hadTab) scope.setAttribute("tabindex", "-1");
    scope.focus({ preventScroll: true });
    if (!hadTab) scope.removeAttribute("tabindex");
    return { scrolled, x: scrollX, y: scrollY };
  });

  try {
    const visited = new Set<string>();
    let checked = 0;
    for (let i = 0; i < steps; i++) {
      await page.keyboard.press("Tab");
      const state = await page.evaluate(() => {
        const scope = document.querySelector<HTMLElement>('[data-phone-zh-scope="1"]');
        const el = document.activeElement as HTMLElement | null;
        if (!el || el === document.body || el === document.documentElement) return { kind: "none" as const };
        if (scope && !scope.contains(el)) return { kind: "left" as const };
        const cls =
          typeof el.className === "string" ? el.className.trim().split(/\s+/).filter(Boolean).slice(0, 3) : [];
        const label = (el.getAttribute("aria-label") || el.textContent || "").trim().replace(/\s+/g, " ").slice(0, 24);
        const id = `${el.tagName.toLowerCase()}${cls.map((c) => `.${c}`).join("")}${label ? ` "${label}"` : ""}`;
        if (el.classList.contains("shell-skip")) return { kind: "skip" as const, id };
        const r = el.getBoundingClientRect();
        // What can show a ring for it: itself and its pseudo-elements, three ancestors, and its cells.
        const parts: [Element, string | null][] = [
          [el, null],
          [el, "::before"],
          [el, "::after"],
        ];
        for (let a = el.parentElement, n = 0; a && n < 3 && a !== scope?.parentElement; a = a.parentElement, n++) {
          parts.push([a, null]);
        }
        for (const child of [...el.children].slice(0, 8)) parts.push([child, null]);
        const named = (p: Element, pseudo: string | null) => {
          const c = typeof p.className === "string" ? p.className.trim().split(/\s+/).filter(Boolean).slice(0, 3) : [];
          return `${p.tagName.toLowerCase()}${c.map((x) => `.${x}`).join("")}${pseudo ?? ""}`;
        };
        const ringStyle = (p: Element, pseudo: string | null) => {
          const s = getComputedStyle(p, pseudo);
          return {
            outlineStyle: s.outlineStyle,
            outlineWidth: s.outlineWidth,
            outlineColor: s.outlineColor,
            outlineOffset: s.outlineOffset,
            boxShadow: s.boxShadow,
          };
        };
        const px = (v: string) => Number.parseFloat(v) || 0;
        /** A part's border box: a pseudo-element placed absolutely in its element by lengths, where it is; else its element's. */
        const boxOf = (p: Element, pseudo: string | null) => {
          const b = p.getBoundingClientRect();
          const own = { left: b.left, top: b.top, right: b.right, bottom: b.bottom };
          if (!pseudo) return own;
          const s = getComputedStyle(p, pseudo);
          if (s.position !== "absolute" || s.transform !== "none" || getComputedStyle(p).position === "static")
            return own;
          const left = b.left + p.clientLeft + px(s.left);
          const top = b.top + p.clientTop + px(s.top);
          const edges = (a: string, z: string) =>
            s.boxSizing === "border-box"
              ? 0
              : px(s[`padding${a}` as "paddingLeft"]) +
                px(s[`padding${z}` as "paddingRight"]) +
                px(s[`border${a}Width` as "borderLeftWidth"]) +
                px(s[`border${z}Width` as "borderRightWidth"]);
          return {
            left,
            top,
            right: left + px(s.width) + edges("Left", "Right"),
            bottom: top + px(s.height) + edges("Top", "Bottom"),
          };
        };
        /** The boxes round a part that clip or scroll, along the axes they do, out to the page's. */
        const clippersOf = (p: Element) => {
          const out: {
            name: string;
            box: { left: number; top: number; right: number; bottom: number };
            x: boolean;
            y: boolean;
          }[] = [];
          for (
            let c = p.parentElement;
            c && c !== document.body && c !== document.documentElement;
            c = c.parentElement
          ) {
            const s = getComputedStyle(c);
            if (s.overflowX === "visible" && s.overflowY === "visible") continue;
            const b = c.getBoundingClientRect();
            const left = b.left + c.clientLeft;
            const top = b.top + c.clientTop;
            out.push({
              name: named(c, null),
              box: { left, top, right: left + c.clientWidth, bottom: top + c.clientHeight },
              x: s.overflowX !== "visible",
              y: s.overflowY !== "visible",
            });
          }
          return out;
        };
        // A ring's transition would read where it starts; each is finished first, to read where it ends.
        const finish = () => {
          for (const a of document.getAnimations()) if (a instanceof CSSTransition) a.finish();
        };
        finish();
        const focused = parts.map(([p, pseudo]) => ({
          name: named(p, pseudo),
          focused: ringStyle(p, pseudo),
          box: boxOf(p, pseudo),
          clippers: clippersOf(p),
        }));
        el.blur();
        finish();
        const resting = parts.map(([p, pseudo]) => ringStyle(p, pseudo));
        el.focus({ preventScroll: true });
        finish();
        const editor = Boolean(el.closest(".cm-editor, .xterm, [contenteditable]"));
        return {
          kind: "element" as const,
          id,
          parts: focused.map((part, at) => ({ ...part, resting: resting[at] ?? part.focused })),
          zeroSize: r.width === 0 || r.height === 0,
          editor,
        };
      });

      if (state.kind === "none" || state.kind === "left") {
        if (checked === 0 && state.kind === "none") issues.push("Tab did not focus any interactive element");
        break;
      }
      if (state.kind === "skip") continue;
      if (visited.has(state.id) && i > 0) {
        // Round the sheet's focus trap once, or a run of the same control.
        if (checked > 0 && [...visited][0] === state.id) break;
      }
      checked++;
      if (!visited.has(state.id)) {
        visited.add(state.id);
        if (state.zeroSize) issues.push(`Tab focused zero-size element ${state.id}`);
        else {
          const verdict = focusVerdict(state.parts satisfies readonly FocusPart[]);
          if (!verdict.ring) issues.push(`Tab focused ${state.id}, which ${verdict.why}`);
        }
      }
      // An editor or a terminal takes Tab as a key of its own.
      if (state.editor) break;
    }
  } finally {
    await page.evaluate(({ scrolled, x, y }) => {
      const active = document.activeElement as HTMLElement | null;
      active?.blur();
      const prev = document.querySelector<HTMLElement>('[data-phone-zh-prev-focus="1"]');
      if (prev) {
        prev.removeAttribute("data-phone-zh-prev-focus");
        prev.focus({ preventScroll: true });
      }
      document.querySelector('[data-phone-zh-scope="1"]')?.removeAttribute("data-phone-zh-scope");
      const put = new Set<Element>();
      for (const [id, top, left] of scrolled) {
        const el = document.querySelector<HTMLElement>(`[data-phone-zh-scroll="${id}"]`);
        if (!el) continue;
        el.scrollTop = top;
        el.scrollLeft = left;
        el.removeAttribute("data-phone-zh-scroll");
        put.add(el);
      }
      // What a Tab scrolled to show a control, from where it rested, goes back there too.
      for (const el of document.querySelectorAll("*")) {
        if ((el.scrollTop || el.scrollLeft) && !put.has(el)) {
          el.scrollTop = 0;
          el.scrollLeft = 0;
        }
      }
      scrollTo({ left: x, top: y, behavior: "instant" });
    }, start);
  }
  return issues;
}

/**
 * 5. No English in visible text, a select's chosen option and an empty field's
 * placeholder included, other than names, addresses, code and the exact strings a
 * flow allows for the screen, by the rules strayEnglish keeps.
 */
export async function checkChineseText(
  page: Pick<Page, "evaluate">,
  extraAllow: readonly string[] = [],
  deferred: readonly string[] = [],
  names: readonly string[] = [],
): Promise<string[]> {
  const rows = await page.evaluate(
    ({ machineText, serverText, nameText }) => {
      const isHidden = (el: Element | null): boolean => {
        for (let cur = el; cur && cur !== document.documentElement; cur = cur.parentElement) {
          if (cur.tagName === "NOSCRIPT") return true;
          if (cur.hasAttribute("hidden")) return true;
          if (
            cur.parentElement?.tagName === "DETAILS" &&
            !cur.parentElement.hasAttribute("open") &&
            cur.tagName !== "SUMMARY"
          )
            return true;
          if (
            cur.classList.contains("dw-sr") ||
            cur.classList.contains("is-away") ||
            cur.classList.contains("plan-room-held")
          )
            return true;
          const st = getComputedStyle(cur);
          if (st.display === "none" || st.visibility === "hidden" || Number.parseFloat(st.opacity) === 0) return true;
        }
        return false;
      };

      const named = (el: Element) => {
        const cls =
          typeof el.className === "string" ? el.className.trim().split(/\s+/).filter(Boolean).slice(0, 3) : [];
        return `${el.tagName.toLowerCase()}${cls.map((c) => `.${c}`).join("")}`;
      };

      const layers = [
        ...document.querySelectorAll('.dw-cmd-layer, .dw-sheet-layer:not(.is-leaving), [role="dialog"]'),
      ].filter((el) => !isHidden(el));
      const root: Element = layers.at(-1) ?? document.body;
      const skip = `script, style, noscript, svg, option, .cm-editor, .xterm, ${machineText}`;
      const where = (el: Element) => ({
        inServerText: Boolean(el.closest(serverText)),
        inName: Boolean(el.closest(nameText)),
      });

      const out: { text: string; where: string; inServerText: boolean; inName: boolean }[] = [];
      // The control plane's own words are read whole, names and code in them included,
      // as a summary such as "Restart memos" sets its name apart in code.
      const server = new Map<Element, string[]>();
      const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
      for (let node = walker.nextNode(); node; node = walker.nextNode()) {
        const el = node.parentElement;
        if (!el || isHidden(el)) continue;
        const said = el.closest(serverText);
        if (said && !el.closest("script, style, noscript, svg")) {
          server.set(said, [...(server.get(said) ?? []), node.textContent ?? ""]);
          continue;
        }
        const text = (node.textContent ?? "").trim();
        if (!text || !/[A-Za-z]{2,}/.test(text)) continue;
        if (el.closest(skip)) continue;
        out.push({ text, where: named(el), ...where(el) });
      }
      for (const [el, parts] of server) {
        const text = parts.join("").replace(/\s+/g, " ").trim();
        if (/[A-Za-z]{2,}/.test(text)) out.push({ text, where: named(el), inServerText: true, inName: true });
      }
      // What a closed select shows is its chosen option.
      // Read by the option itself, as a select may hold names and words both.
      for (const select of root.querySelectorAll("select")) {
        const chosen = (select as HTMLSelectElement).selectedOptions[0];
        if (isHidden(select) || !chosen || chosen.closest(machineText)) continue;
        const text = chosen.textContent?.trim() ?? "";
        if (/[A-Za-z]{2,}/.test(text)) out.push({ text, where: `${named(select)} (chosen option)`, ...where(select) });
      }
      // An empty field shows its placeholder.
      for (const field of root.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>(
        "input[placeholder], textarea[placeholder]",
      )) {
        if (isHidden(field) || field.value || field.closest(machineText)) continue;
        const text = field.placeholder.trim();
        if (/[A-Za-z]{2,}/.test(text))
          out.push({ text, where: `${named(field)} (placeholder)`, inServerText: false, inName: false });
      }
      return out;
    },
    { machineText: MACHINE_TEXT, serverText: SERVER_TEXT, nameText: NAME_TEXT },
  );

  const rules = { allow: [...DEFAULT_LATIN_ALLOWLIST, ...extraAllow], names, deferred };
  const issues: string[] = [];
  const seen = new Set<string>();
  for (const row of rows satisfies readonly TextRow[]) {
    const words = strayEnglish(row, rules);
    if (words.length === 0) continue;
    const key = `${row.where}:${words.join(",")}`;
    if (seen.has(key)) continue;
    seen.add(key);
    issues.push(`English [${words.slice(0, 5).join(", ")}] in ${row.where}: "${row.text.slice(0, 80)}"`);
  }
  return issues.slice(0, 25);
}
