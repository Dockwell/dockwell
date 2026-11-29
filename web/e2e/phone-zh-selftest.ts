// SPDX-License-Identifier: AGPL-3.0-only

// Shows that phone-zh.ts's checks catch what they say they do: each planted page
// holds one kind of bug and must fail its check, and a clean page must pass every
// check. phone-zh-flow.ts runs it first; on its own it's
//   node web/e2e/phone-zh-selftest.ts
// with CHROMIUM_PATH naming Chromium if it isn't /usr/bin/chromium.

import { pathToFileURL } from "node:url";

import { type Browser, chromium } from "playwright-core";

import { checkPhoneZh, type PhoneZhIssue } from "./phone-zh.ts";

/** A planted page: its body, and the kind of finding (with a word of its detail) it must give, or none. */
interface Plant {
  name: string;
  body: string;
  expect: { kind: PhoneZhIssue["kind"]; detail: string } | null;
}

const STYLE = `
  * { box-sizing: border-box; }
  body { margin: 0; font: 14px/20px sans-serif; }
  #main { padding: 16px; }
  button, a { font: inherit; }
  .t { display: inline-flex; align-items: center; justify-content: center; min-width: 44px; height: 44px; padding: 0 12px; border: 1px solid #888; background: #fff; }
  .t:focus-visible { outline: 2px solid #2450d6; outline-offset: 2px; }
`;

const PLANTS: readonly Plant[] = [
  {
    name: "a clean page",
    body: `<h1>服务器</h1><p>这台服务器上有两个应用。</p>
      <button class="t">添加服务器</button> <a class="t" href="#x">查看全部</a>
      <select class="t"><option>所有服务器</option></select>`,
    expect: null,
  },
  {
    name: "a machine name cut with an ellipsis, in a row that clips",
    body: `<div style="display: flex; gap: 4px; width: 120px; overflow: hidden; white-space: nowrap"><span style="flex: 0 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; font-family: monospace">registry.example.com/team/web:1.27-alpine</span><span style="flex: none">更新</span></div><button class="t">打开</button>`,
    expect: null,
  },
  {
    name: "a label clipped inside a span",
    body: `<button class="t" style="width: 60px; overflow: hidden; white-space: nowrap; justify-content: flex-start"><span>保存所有更改并继续</span></button>`,
    expect: { kind: "clipped", detail: "保存所有更改" },
  },
  {
    name: "a Chinese title truncated with an ellipsis",
    body: `<h1 style="width: 60px; overflow: hidden; white-space: nowrap; text-overflow: ellipsis" title="服务器和应用的概览">服务器和应用的概览</h1>`,
    expect: { kind: "clipped", detail: "服务器和应用" },
  },
  {
    name: "a hit area over a neighbour's edge",
    body: `<style>
        .chips { display: flex; flex-wrap: wrap; gap: 4px; width: 150px; }
        .chip { position: relative; display: inline-flex; height: 22px; padding: 0 6px; border: 1px solid #888; }
        .chip::after { content: ""; position: absolute; left: 50%; top: 50%; transform: translate(-50%, -50%); width: 100%; min-width: 44px; height: 44px; }
        .chip:focus-visible { outline: 2px solid #2450d6; }
      </style>
      <div class="chips"><a class="chip" href="#a">订单服务</a><a class="chip" href="#b">搜索索引服务</a><a class="chip" href="#c">邮件</a><a class="chip" href="#d">计费任务</a></div>`,
    expect: { kind: "overlap", detail: "hit area covers" },
  },
  {
    name: "a hit area that takes no taps",
    body: `<style>
        .small { position: relative; display: inline-block; font-size: 12px; line-height: 16px; }
        .small::after { content: ""; position: absolute; inset: -14px; pointer-events: none; }
        .small:focus-visible { outline: 2px solid #2450d6; }
      </style><div><a class="small" href="#a">详情</a></div>`,
    expect: { kind: "touch-target", detail: "takes taps over" },
  },
  {
    name: "a resting box-shadow and no focus style",
    body: `<button style="height: 44px; min-width: 44px; border: 1px solid #888; background: #fff; box-shadow: 0 1px 0 #ccc; outline: none">取消</button>`,
    expect: { kind: "focus", detail: "no focus ring" },
  },
  {
    name: "an English button in zh-CN",
    body: `<button class="t">Add server</button>`,
    expect: { kind: "english", detail: "Add" },
  },
  {
    name: "an English option chosen in a select",
    body: `<select class="t"><option>All servers</option><option>服务器</option></select>`,
    expect: { kind: "english", detail: "All" },
  },
  {
    name: "a page wider than the viewport",
    body: `<div style="width: 520px; height: 20px; background: #eee">宽</div>`,
    expect: { kind: "overflow", detail: "sideways" },
  },
];

/** Runs every plant at 360 px and throws, naming each, if a check misses a bug or fails a clean page. */
export async function phoneZhSelfTest(browser: Browser): Promise<void> {
  const context = await browser.newContext({ viewport: { width: 360, height: 780 }, locale: "zh-CN" });
  const wrong: string[] = [];
  try {
    const page = await context.newPage();
    for (const plant of PLANTS) {
      await page.setContent(
        `<!doctype html><html lang="zh-CN"><head><meta name="viewport" content="width=device-width"><style>${STYLE}</style></head><body><main id="main" tabindex="-1">${plant.body}</main></body></html>`,
      );
      const found: PhoneZhIssue[] = [];
      await checkPhoneZh(page, `selftest-${plant.name}`, { widths: [360], collect: found });
      const { expect } = plant;
      if (expect === null) {
        if (found.length > 0) {
          wrong.push(`${plant.name} should pass, but: ${found.map((f) => `[${f.kind}] ${f.detail}`).join("; ")}`);
        }
      } else if (!found.some((f) => f.kind === expect.kind && f.detail.includes(expect.detail))) {
        wrong.push(
          `${plant.name} should fail its ${expect.kind} check, but found: ${found.map((f) => `[${f.kind}] ${f.detail}`).join("; ") || "nothing"}`,
        );
      }
    }
  } finally {
    await context.close();
  }
  if (wrong.length > 0) throw new Error(`phone-zh self-test:\n  ${wrong.join("\n  ")}`);
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const browser = await chromium.launch({ executablePath: process.env["CHROMIUM_PATH"] ?? "/usr/bin/chromium" });
  try {
    await phoneZhSelfTest(browser);
    console.log(`phone-zh self-test: ${PLANTS.length} pages, every check behaved`);
  } finally {
    await browser.close();
  }
}
