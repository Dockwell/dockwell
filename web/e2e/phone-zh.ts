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
//      sheet): the focused style has to differ from the unfocused one.
//   5. No English in visible text other than names, addresses, code and the exact
//      control-plane strings a flow lists as deferred to #402.
//   6. Screenshots of each state when SHOTS / --shots / PHONE_ZH_SHOTS is set.
//
// phone-zh-selftest.ts plants each kind of bug on a page and shows every check fails
// on it, and passes on a clean page; the flow runs it first.

import { mkdir } from "node:fs/promises";
import { join, resolve } from "node:path";

import type { Page } from "playwright-core";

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
   * Exact control-plane strings this screen shows in English until #402 translates
   * them, as the flow's itemised list gives them for this screen. A part that changes
   * from run to run is a typed placeholder: {commit} a short commit hash, {version} a
   * version, {n} a number, {name} a name with no spaces.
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
  'code, pre, kbd, samp, [translate="no"], .is-machine, .files-entry-name, .files-viewer-name, .files-tree-name, .files-crumb-here, .dw-digest-hash, .build-log-text, .apps-phone-name, .apps-phone-image, .apps-name, .apps-image, .servers-phone-name, .servers-phone-chosen-name, .new-app-entry-name, .catalog-icon, .dw-diff-from, .dw-diff-to';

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

      // 4. A focus ring on every Tab stop
      if (!options.skipFocus) {
        const focusProblems = await checkKeyboardFocus(page, options.focusSteps ?? 30);
        for (const detail of focusProblems) issues.push({ screen, width, kind: "focus", detail });
      }

      // 5. Stray English in visible text
      const english = await checkChineseText(page, options.allow ?? [], options.deferred ?? []);
      for (const detail of english) issues.push({ screen, width, kind: "english", detail });

      // 6. Direct screenshots if PHONE_ZH_SHOTS / shotsDir is set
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
    }

    if (options.shoot) {
      await options.shoot(page, `phone-zh-${screen}`);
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

/** 1. No element wider than the viewport and no active dialog past the screen edge. */
export async function checkNoOverflow(page: Page): Promise<string | undefined> {
  const edge = await pastTheEdge(page);
  if (edge.wider > 0) return `page scrolls sideways by ${edge.wider} px: ${edge.what}`;
  const dialogEdge = await page.evaluate(() => {
    const vw = document.documentElement.clientWidth;
    for (const d of document.querySelectorAll('[role="dialog"], .dw-cmd, .dw-toast')) {
      const style = getComputedStyle(d);
      if (style.display === "none" || style.visibility === "hidden" || Number.parseFloat(style.opacity) === 0) continue;
      const r = d.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) continue;
      if (r.left < -1 || r.right > vw + 1) {
        return `${d.tagName.toLowerCase()}.${String(d.className).trim().split(/\s+/).join(".")} spans ${Math.round(r.left)}..${Math.round(r.right)} px (viewport ${vw} px)`;
      }
    }
    return undefined;
  });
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
  return page.evaluate((machineText) => {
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
    const machineName = (el: Element, text: string) =>
      Boolean(el.closest(machineText)) || (!/[㐀-鿿]/.test(text) && /^[\w.@:/+~=-]+$/.test(text));

    // A. Clipped text, line by line, against every clipping ancestor.
    const seenClipped = new Set<string>();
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
      let lines = [...range.getClientRects()]
        .filter((r) => r.width >= 1 && r.height >= 1)
        .map((r) => {
          const middle = r.top + r.height / 2;
          const half = Math.min(r.height, em) / 2;
          return { left: r.left, right: r.right, top: middle - half, bottom: middle + half };
        });
      if (lines.length === 0) continue;
      // The page's own overflow is the viewport's, as while a sheet holds its scroll; a box
      // that scrolls shows what's past its edge by scrolling, so what's beyond it isn't cut.
      for (
        let c: Element | null = el;
        c && c !== document.body && c !== document.documentElement;
        c = c.parentElement
      ) {
        const st = getComputedStyle(c);
        const scrolls = (v: string) => v === "auto" || v === "scroll";
        const clipX = clips(st.overflowX);
        const clipY = clips(st.overflowY);
        const scroller = scrolls(st.overflowX) || scrolls(st.overflowY);
        if (!clipX && !clipY) {
          if (scroller) break;
          continue;
        }
        const box = c.getBoundingClientRect();
        const left = box.left + c.clientLeft;
        const top = box.top + c.clientTop;
        const right = left + c.clientWidth;
        const bottom = top + c.clientHeight;
        let cut = "";
        for (const line of lines) {
          if (clipX && (line.left < left - 1 || line.right > right + 1)) cut = "horizontal";
          if (clipY && (line.top < top - 1 || line.bottom > bottom + 1)) cut = cut || "vertical";
          if (cut) break;
        }
        if (!cut) {
          if (scroller) break;
          continue;
        }
        const truncated = st.textOverflow === "ellipsis" || (st.webkitLineClamp && st.webkitLineClamp !== "none");
        if (truncated && machineName(el, text)) {
          // What shows of it is what's inside this box, which the boxes round it check in turn.
          lines = lines.map((line) => ({
            left: clipX ? Math.max(line.left, left) : line.left,
            right: clipX ? Math.min(line.right, right) : line.right,
            top: clipY ? Math.max(line.top, top) : line.top,
            bottom: clipY ? Math.min(line.bottom, bottom) : line.bottom,
          }));
          if (scroller) break;
          continue;
        }
        const key = `${named(c)}:${text.slice(0, 24)}`;
        if (!seenClipped.has(key)) {
          seenClipped.add(key);
          out.push({
            kind: "clipped",
            detail: `${cut} clip of "${text.slice(0, 40)}" (${named(el)}) by ${named(c)}${truncated ? " (truncated prose)" : ""}`,
          });
        }
        break;
      }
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

    return out.slice(0, 15);
  }, MACHINE_TEXT);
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
 * each stop compare the focused style with the unfocused one: an outline or a
 * box-shadow has to change on the control, an ancestor that holds it, its cells or
 * its pseudo-elements. A resting shadow alone isn't a ring. Focus, and where the page
 * was scrolled, are put back after.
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
        const look = () =>
          parts
            .map(([p, pseudo]) => {
              const s = getComputedStyle(p, pseudo);
              const outline =
                s.outlineStyle !== "none" && Number.parseFloat(s.outlineWidth) > 0
                  ? `${s.outlineStyle} ${s.outlineWidth} ${s.outlineColor} ${s.outlineOffset}`
                  : "none";
              return `${outline}|${s.boxShadow}`;
            })
            .join(";");
        // A ring's transition would read where it starts; each is finished first, to read where it ends.
        const finish = () => {
          for (const a of document.getAnimations()) if (a instanceof CSSTransition) a.finish();
        };
        finish();
        const focused = look();
        el.blur();
        finish();
        const resting = look();
        el.focus({ preventScroll: true });
        finish();
        const editor = Boolean(el.closest(".cm-editor, .xterm, [contenteditable]"));
        return {
          kind: "element" as const,
          id,
          ring: focused !== resting,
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
        else if (!state.ring) issues.push(`Tab focused ${state.id}, which shows no focus ring`);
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
      for (const [id, top, left] of scrolled) {
        const el = document.querySelector<HTMLElement>(`[data-phone-zh-scroll="${id}"]`);
        if (!el) continue;
        el.scrollTop = top;
        el.scrollLeft = left;
        el.removeAttribute("data-phone-zh-scroll");
      }
      scrollTo({ left: x, top: y, behavior: "instant" });
    }, start);
  }
  return issues;
}

/**
 * 5. No English in visible text, a select's chosen option and an empty field's
 * placeholder included, other than names, addresses, code and the exact strings a
 * flow allows for the screen.
 */
export async function checkChineseText(
  page: Page,
  extraAllow: readonly string[] = [],
  deferred: readonly string[] = [],
): Promise<string[]> {
  const rawNodes = await page.evaluate((machineText) => {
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
    const skip = `script, style, noscript, svg, option, .cm-editor, .xterm, ${machineText}`;

    const rows: { text: string; where: string }[] = [];
    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const text = (node.textContent ?? "").trim();
      if (!text || !/[A-Za-z]{2,}/.test(text)) continue;
      const el = node.parentElement;
      if (!el || isHidden(el) || el.closest(skip)) continue;
      rows.push({ text, where: named(el) });
    }
    // What a closed select shows is its chosen option.
    for (const select of root.querySelectorAll("select")) {
      if (isHidden(select) || select.closest(machineText)) continue;
      const text = (select as HTMLSelectElement).selectedOptions[0]?.textContent?.trim() ?? "";
      if (/[A-Za-z]{2,}/.test(text)) rows.push({ text, where: `${named(select)} (chosen option)` });
    }
    // An empty field shows its placeholder.
    for (const field of root.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>(
      "input[placeholder], textarea[placeholder]",
    )) {
      if (isHidden(field) || field.value || field.closest(machineText)) continue;
      const text = field.placeholder.trim();
      if (/[A-Za-z]{2,}/.test(text)) rows.push({ text, where: `${named(field)} (placeholder)` });
    }
    return rows;
  }, MACHINE_TEXT);

  const escapeRegExp = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  // Whole words only: an allowed "IP" leaves "SHIP" alone.
  const edge = (c: string) => (/\w/.test(c) ? "\\b" : "");
  const exactly = (s: string) => new RegExp(`${edge(s[0] ?? "")}${escapeRegExp(s)}${edge(s.at(-1) ?? "")}`, "g");
  const PLACEHOLDERS: Record<string, string> = {
    "\\{commit\\}": "[0-9a-f]{7,40}",
    "\\{version\\}": "v?\\d+(?:\\.\\d+){1,3}(?:-[\\w.]+)?",
    "\\{n\\}": "\\d+",
    "\\{name\\}": "[\\w.@-]+",
  };
  const template = (s: string) => {
    let source = escapeRegExp(s);
    for (const [from, to] of Object.entries(PLACEHOLDERS)) source = source.replaceAll(from, to);
    return new RegExp(`${edge(s[0] ?? "")}${source}${edge(s.at(-1) ?? "")}`, "g");
  };
  // Names, longest first, so "Docker Compose" goes before "Docker". One of several words
  // ("Debian GNU/Linux 13 (trixie)") goes before addresses and code, which would take
  // part of it; a one-word name after them, so a name inside a path leaves no half of it.
  const allNames = [...new Set([...DEFAULT_LATIN_ALLOWLIST, ...extraAllow])]
    .filter(Boolean)
    .sort((a, b) => b.length - a.length);
  const phrases = allNames.filter((n) => /\s/.test(n)).map(exactly);
  const names = allNames.filter((n) => !/\s/.test(n)).map(exactly);
  const issues: string[] = [];
  const seen = new Set<string>();
  for (const { text, where } of rawNodes) {
    // The deferred strings first, whole, as they hold versions and hashes of their own.
    let stripped = text;
    for (const pattern of deferred.filter(Boolean).map(template)) stripped = stripped.replace(pattern, " ");
    for (const pattern of phrases) stripped = stripped.replace(pattern, " ");
    // Then addresses and code: URLs, email addresses, image references, domains, paths,
    // dotfiles, commit hashes, versions, environment keys, ids, revisions and numbers
    // with units. They go before names, so a name inside a path leaves no half of it.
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
    for (const pattern of names) stripped = stripped.replace(pattern, " ");

    const words = stripped.match(/[A-Za-z][A-Za-z0-9_'’-]*[A-Za-z0-9]/g) ?? [];
    if (words.length > 0) {
      const key = `${where}:${words.join(",")}`;
      if (!seen.has(key)) {
        seen.add(key);
        issues.push(`English [${words.slice(0, 5).join(", ")}] in ${where}: "${text.slice(0, 80)}"`);
      }
    }
  }
  return issues.slice(0, 25);
}
