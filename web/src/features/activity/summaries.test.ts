// SPDX-License-Identifier: AGPL-3.0-only

import { readdirSync, readFileSync } from "node:fs";
import { join, relative, resolve } from "node:path";

import { i18n } from "@lingui/core";
import { describe, expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { setDisplayTimeZone } from "../../lib/format";
import { inReadersZone, type KnownNames, summaryInWords } from "./summaries";

// Vitest runs in the panel's package, web/.
const repo = resolve("..");

function files(dir: string, keep: (name: string) => boolean): string[] {
  const out: string[] = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name !== "node_modules" && entry.name !== "testdata") out.push(...files(path, keep));
    } else if (keep(entry.name)) out.push(path);
  }
  return out;
}

/** Every name known, so the coverage tests measure the templates alone. */
const ANY: KnownNames = { has: () => true };

/** What stands in for a value: a name that fits every slot but a number, a count, or an engine. */
const SAMPLE = "a.example.com";

/**
 * Where a summary is set in Go: `Summary: …`, `summary := …`, `summary = …`, `.summary = …`. What isn't a change's
 * title, though the field has the name, is left out by its file or its words.
 */
const GO_SUMMARY = /(?:\bSummary:|\bsummary\s*:?=|\.summary\s*=|\bSummary\s*=)\s*(.*)$/;

/** A variable a file passes as a change's Summary, as loss_policy.go passes words (the re-check's N3). */
const SUMMARY_VAR = /\bSummary:\s*([a-z]\w*)\s*[,}]/g;

/**
 * A function that builds a title, as `cleanupSummary` or `upgradeSummary` does: what it returns is a title too (the
 * re-check's N3). Those that build something else by the same name are left out by their files.
 */
const SUMMARY_FUNC = /^func (?:\([^)]*\) )?\w*Summary\(/;
const NOT_SUMMARY_FUNCS = [
  "internal/cli/apicli/builds.go",
  "internal/cli/apicli/commands.go",
  "internal/catalog/",
  "internal/docker/",
];
const NOT_TITLES = [
  // The steps an import lists, a CI status, what a panel's evidence says, a package's summary.
  "internal/control/importapi/",
  "internal/control/cistatus/",
  "internal/agent/",
  "internal/mesh/meshtest/",
  // A step's own progress, or a stale plan, not a title.
  "Superseded by",
  "Deploy discarded",
  "Deploy plan became stale",
  // A toolbox action titles itself in its own words, and so does a websites batch ("Pause, Resume on 3 website(s)").
  "internal/control/changes/toolbox.go",
  "internal/control/websites/handy.go",
];

/** Samples for templates whose values have a shape of their own: counts, engines. */
const SAMPLES: Record<string, string> = {
  "Scale %s to %s": "Scale web to 3 replicas",
  "Pin %s to %s": "Pin web to 2 servers",
  '"Add a " + name + " replica on " + target.GetServerName()': "Add a PostgreSQL replica on web-2",
  '"Remove the " + pgreplica.Name(row.spec.GetEngine()) + " replica on " + h.replicaServerName(ctx, row.spec.GetServer())':
    "Remove the PostgreSQL replica on web-2",
  '"Promote the " + name + " replica on " + target': "Promote the PostgreSQL replica on web-2",
  "Upgrade the %s on %s to %s": "Upgrade the agents on 3 servers to v0.49.0",
  "Roll back %s": "Roll back Install updates on web-1",
  "%s %s on %s": "Restart nginx on web-1 and web-2",
  "Label %s %s": "Label web-1, web-2 region=eu, without pool",
};

/** The template a Go line sets, as its format, or its literals joined around what goes between them. */
function goTemplate(rhs: string): string | undefined {
  const sprintf = /fmt\.Sprintf\(("(?:[^"\\]|\\.)*")/.exec(rhs);
  if (sprintf?.[1]) return JSON.parse(sprintf[1]) as string;
  if (!rhs.startsWith('"')) return undefined;
  // Literals and what's between them, to the first comma, brace or bracket outside a literal.
  let out = "";
  let i = 0;
  let depth = 0;
  while (i < rhs.length) {
    const c = rhs[i];
    if (c === '"') {
      const end = /^"(?:[^"\\]|\\.)*"/.exec(rhs.slice(i));
      if (!end) break;
      out += JSON.parse(end[0]) as string;
      i += end[0].length;
      continue;
    }
    if (c === "(" || c === "[") depth++;
    if ((c === ")" || c === "]") && depth > 0) depth--;
    else if (depth === 0 && (c === "," || c === "}" || c === ")")) break;
    if (c === "+" && depth === 0) out += "%s";
    i++;
  }
  return out.replace(/%s%s/g, "%s");
}

function sample(template: string, raw: string): string {
  if (SAMPLES[template]) return SAMPLES[template];
  if (SAMPLES[raw]) return SAMPLES[raw];
  return template
    .replace(/%s replica on/, "PostgreSQL replica on")
    .replace(/%[sqv]/g, SAMPLE)
    .replace(/%d/g, "3");
}

/** Every change title the sources make, each as a sample, with where it's made. */
function titles(): { where: string; template: string; sample: string }[] {
  const out: { where: string; template: string; sample: string }[] = [];
  for (const path of [
    ...files(join(repo, "internal"), (n) => n.endsWith(".go") && !n.endsWith("_test.go")),
    ...files(join(repo, "cmd"), (n) => n.endsWith(".go") && !n.endsWith("_test.go")),
  ]) {
    const where = relative(repo, path);
    const text = readFileSync(path, "utf8");
    const lines = text.split("\n");
    // Each variable the file titles a change with, other than summary itself, set where it's assigned.
    const vars = [...text.matchAll(SUMMARY_VAR)].map((m) => m[1]).filter((v) => v !== "summary");
    const assigned = vars.length ? new RegExp(`\\b(?:${vars.join("|")})\\s*:?=\\s*(.*)$`) : undefined;
    let inSummaryFunc = false;
    for (const [n, line] of lines.entries()) {
      if (SUMMARY_FUNC.test(line)) inSummaryFunc = !NOT_SUMMARY_FUNCS.some((x) => where.startsWith(x));
      else if (line.startsWith("}")) inSummaryFunc = false;
      const returned = inSummaryFunc ? /^\s*return (.*)$/.exec(line) : null;
      const m = returned ?? GO_SUMMARY.exec(line) ?? assigned?.exec(line) ?? null;
      if (!m?.[1] || /^(cmp\.Or|cmpOr)\(\w+,\s*$/.test(m[1])) continue;
      // cmp.Or(m.GetSummary(), …) and cmpOr(strings.TrimSpace(summary), …) give their own title where none was asked.
      const rhs = m[1].replace(/^(?:cmp\.Or|cmpOr)\((?:[^(),]|\([^()]*\))*,\s*/, "").trim();
      const template = goTemplate(rhs);
      if (!template || template.trim() === "" || template === "%s") continue;
      if (NOT_TITLES.some((x) => where.startsWith(x) || template.includes(x) || line.includes(x))) continue;
      out.push({ where: `${where}:${n + 1}`, template, sample: sample(template, rhs.replace(/,\s*$/, "")) });
    }
  }
  for (const path of files(join(repo, "web/src"), (n) => /\.tsx?$/.test(n) && !n.includes(".test."))) {
    const text = readFileSync(path, "utf8");
    for (const m of text.matchAll(/summary: t`([^`]*)`/g)) {
      const template = m[1] ?? "";
      out.push({
        where: relative(repo, path),
        template,
        sample: template.replace(/\$\{([^}]*)\}/g, (_, value: string) =>
          /length|count|port/i.test(value) ? "3" : SAMPLE,
        ),
      });
    }
  }
  // The CLI titles what it plans from the kind, in apicli's changeSummary.
  for (const said of [
    "Run nginx:1.27 as web",
    "Send git.example.com to gitea",
    "Run backup on a schedule",
    "Delete web",
    "Change the domain git.example.com",
    "Add the variable LOG_LEVEL",
    "Remove the secret DB_PASSWORD",
    "Change the alert rule high-cpu",
    "Delete the volume data",
    // The kinds the re-check found unworded (N3); the Go test in internal/cli holds NOUNS to every kind there is.
    "Add the database user shop_app",
    "Change the server host web-1",
    "Change the docker daemon web-1",
    "Change automatic updates on web-1",
    "Change the app owner shop",
    "Add the git deploy_key k1",
    "Change the database logical shop",
    "Add the database replica r1",
    "Add the compose template t1",
    "Remove the container c1",
  ]) {
    out.push({ where: "internal/cli/apicli/commands.go", template: said, sample: said });
  }
  return out;
}

/** Lowercase technical words from English templates that zh-CN legitimately keeps as written. */
const ZH_KEPT_WORDS = new Set(["ufw", "jail"]);

/** Fixed lowercase English words from a template that leaked verbatim into a zh-CN rendering. */
function leakedEnglish(template: string, said: string): string[] {
  const literal = template.replace(/\$\{[^}]*\}|%[sqvd]/g, " ");
  const literalWords = new Set(literal.match(/\b[a-z][a-z'-]+\b/g) ?? []);
  const saidWords = new Set(said.replaceAll(SAMPLE, " ").match(/\b[a-z][a-z'-]+\b/g) ?? []);
  return [...literalWords].filter((w) => !ZH_KEPT_WORDS.has(w) && saidWords.has(w));
}

describe("every change title in the reader's language (#1049's review, M1)", () => {
  it("finds the titles it looks for", () => {
    const all = titles();
    expect(all.length).toBeGreaterThan(150);
    expect(all.some((t) => t.template === "Scale %s to %s")).toBe(true);
    expect(all.some((t) => t.template.startsWith("Create the project $"))).toBe(true);
    expect(all.some((t) => t.template.startsWith("Update kept-open ports for $"))).toBe(true);
  });

  it("words each title the control plane, the CLI and the panel make", () => {
    const unworded = titles()
      .filter((t) => summaryInWords(t.sample, i18n, ANY) === undefined)
      .map((t) => `${t.where}: "${t.template}" (as "${t.sample}")`);
    expect(unworded, "add each to summaries.ts").toEqual([]);
  });

  it("says each in zh-CN, with none of the English template left", async () => {
    await activateLocale("zh-CN");
    try {
      const english = titles().flatMap((t) => {
        const said = summaryInWords(t.sample, i18n, ANY);
        if (said === undefined) return [`${t.where}: "${t.template}" (unworded)`];
        // What's left of the template once its values are taken out: none of it should read as before.
        const words = t.sample.replaceAll(SAMPLE, "").replace(/\d+/g, "").trim();
        if (words.length > 3 && said.includes(words)) return [`${t.where}: "${t.template}" => "${said}"`];
        // Also catch partial matches by broad fallbacks (e.g. "Update … on …") leaving English template words behind.
        if (t.where !== "internal/cli/apicli/commands.go") {
          const leaked = leakedEnglish(t.template, said);
          if (leaked.length > 0) return [`${t.where}: "${t.template}" => "${said}" (left: ${leaked.join(", ")})`];
        }
        return [];
      });
      expect(english).toEqual([]);
    } finally {
      await activateLocale("en");
    }
  });

  it("says a restore's backup time an older title wrote in UTC in the reader's own zone (#1206 audit, B1)", () => {
    setDisplayTimeZone("America/Los_Angeles");
    try {
      expect(inReadersZone("6 Dec 2026, 07:22", "en")).toBe("5 Dec 2026, 23:22");
      expect(inReadersZone("whenever", "en")).toBe("whenever");
      // Nothing that only looks like a time: Date.UTC would roll these over into another.
      expect(inReadersZone("31 Feb 2026, 07:22", "en")).toBe("31 Feb 2026, 07:22");
      expect(inReadersZone("6 Dec 2026, 24:00", "en")).toBe("6 Dec 2026, 24:00");
      expect(inReadersZone("6 Dec 2026, 07:60", "en")).toBe("6 Dec 2026, 07:60");
      expect(
        summaryInWords("Restore shop-data as shop-data-restored, from its backup of 6 Dec 2026, 07:22", i18n, ANY),
      ).toBe("Restore shop-data as shop-data-restored, from its backup of 5 Dec 2026, 23:22");
      // A project since deleted isn't a name the panel knows: the title keeps its words, and its time moves all the same.
      expect(summaryInWords("Restore gone as gone-restored, from its backup of 6 Dec 2026, 07:22", i18n)).toBe(
        "Restore gone as gone-restored, from its backup of 5 Dec 2026, 23:22",
      );
      // A new title leaves the time to the plan, which says it in the reader's zone too.
      expect(summaryInWords("Restore shop-data as shop-data-restored", i18n, ANY)).toBe(
        "Restore shop-data as shop-data-restored",
      );
    } finally {
      setDisplayTimeZone("");
    }
  });

  it("leaves a title someone typed exactly as typed, whatever names it has (L5, N4)", async () => {
    // What the panel knows: two servers, two apps, a project.
    const known = new Set(["web-1", "web-2", "shop", "blog", "tools"]);
    const knows: KnownNames = { has: (name) => known.has(name) };
    await activateLocale("zh-CN");
    try {
      for (const typed of [
        "Stop the noisy job on Friday",
        "Start the queue again on Monday",
        "Hand over the keys from Bob on Monday",
        "Add caching to checkout",
        "Remove old cron jobs from worker",
        "Move shop to the new server next week",
        "Pin nginx to 1.27 for now",
        "Remove the old replica on Friday",
        "Tidy the blog's settings",
        "Add the tools project",
      ]) {
        expect(summaryInWords(typed, i18n, knows), typed).toBeUndefined();
      }
      // An undo of one keeps it as typed, its prefix in the reader's words.
      expect(summaryInWords("Undo: Add the tools project", i18n, knows)).toBe("撤销：Add the tools project");
      // Dockwell's own, naming what the panel knows, is worded.
      expect(summaryInWords("Cordon web-2", i18n, knows)).toBe("隔离 web-2");
      expect(summaryInWords("Move shop to web-1", i18n, knows)).toBe("将 shop 迁移到 web-1");
      // The same template naming what the panel doesn't know stays as it is.
      expect(summaryInWords("Cordon friday", i18n, knows)).toBeUndefined();
    } finally {
      await activateLocale("en");
    }
  });

  it("words firewall rule titles in zh-CN without falling through to the broad Update template", async () => {
    const known = new Set(["hz-1"]);
    const knows: KnownNames = { has: (name) => known.has(name) };
    await activateLocale("zh-CN");
    try {
      expect(summaryInWords("Update kept-open ports for deny-outofdate on hz-1", i18n, knows)).toBe(
        "更新 hz-1 上 deny-outofdate 保持开放的端口",
      );
      expect(summaryInWords("Update deny-outofdate and allow 8443/tcp on hz-1", i18n, knows)).toBe(
        "在 hz-1 上更新 deny-outofdate 并允许 8443/tcp",
      );
      expect(summaryInWords("Update deny-outofdate and allow addresses on hz-1", i18n, knows)).toBe(
        "在 hz-1 上更新 deny-outofdate 并允许这些地址",
      );
      expect(summaryInWords("Edit the rule deny-outofdate on hz-1", i18n, knows)).toBe(
        "编辑 hz-1 上的规则 deny-outofdate",
      );
      expect(summaryInWords("Allow 8443/tcp on hz-1", i18n, knows)).toBe("在 hz-1 上允许 8443/tcp");
      expect(summaryInWords("Deny 8443/udp on hz-1", i18n, knows)).toBe("在 hz-1 上拒绝 8443/udp");
      expect(summaryInWords("Allow addresses on hz-1", i18n, knows)).toBe("在 hz-1 上允许这些地址");
      expect(summaryInWords("Deny addresses on hz-1", i18n, knows)).toBe("在 hz-1 上拒绝这些地址");
      expect(summaryInWords("Deny everything else on hz-1", i18n, knows)).toBe("在 hz-1 上拒绝其他一切流量");
      expect(summaryInWords("Let in what no rule drops on hz-1", i18n, knows)).toBe("在 hz-1 上放行没有规则丢弃的流量");
      // Unknown server names stay as typed.
      expect(summaryInWords("Update kept-open ports for deny-outofdate on Friday", i18n, knows)).toBeUndefined();
      expect(summaryInWords("Deny addresses on Friday", i18n, knows)).toBeUndefined();
    } finally {
      await activateLocale("en");
    }
  });

  it("words live fleet DNS move titles in zh-CN and keeps unknown domains as typed (ADR 0138)", async () => {
    const known = new Set(["app.example.com"]);
    const knows: KnownNames = { has: (name) => known.has(name) };
    await activateLocale("zh-CN");
    try {
      expect(summaryInWords("Start moving app.example.com DNS from Cloudflare to Hetzner DNS", i18n, knows)).toBe(
        "开始将 app.example.com 的 DNS 从 Cloudflare 迁移至 Hetzner DNS",
      );
      expect(
        summaryInWords("Start moving app.example.com DNS from Cloudflare (cf-1) to Cloudflare (cf-2)", i18n, knows),
      ).toBe("开始将 app.example.com 的 DNS 从 Cloudflare (cf-1) 迁移至 Cloudflare (cf-2)");
      expect(summaryInWords("Cancel moving app.example.com DNS to Hetzner DNS", i18n, knows)).toBe(
        "取消将 app.example.com 的 DNS 迁移至 Hetzner DNS",
      );
      expect(
        summaryInWords("Cancel moving app.example.com DNS to Hetzner DNS and release new records", i18n, knows),
      ).toBe("取消将 app.example.com 的 DNS 迁移至 Hetzner DNS 并释放新记录");
      expect(summaryInWords("Finish moving app.example.com DNS to Hetzner DNS", i18n, knows)).toBe(
        "完成将 app.example.com 的 DNS 迁移至 Hetzner DNS",
      );
      expect(
        summaryInWords("Finish moving app.example.com DNS to Hetzner DNS and release old records", i18n, knows),
      ).toBe("完成将 app.example.com 的 DNS 迁移至 Hetzner DNS 并释放旧记录");
      expect(
        summaryInWords("Start moving unknown.example.com DNS from Cloudflare to Hetzner DNS", i18n, knows),
      ).toBeUndefined();
    } finally {
      await activateLocale("en");
    }
  });
});

it("translates Docker upgrade titles with one version or a mix of releases", async () => {
  await activateLocale("zh-CN");
  try {
    const known = new Set(["alpha", "bravo"]);
    expect(summaryInWords("Upgrade Docker on alpha and bravo to 27.5.1", i18n, known)).toBe(
      "将 alpha and bravo 上的 Docker 升级到 27.5.1",
    );
    expect(summaryInWords("Upgrade Docker on alpha to the selected releases", i18n, known)).toBe(
      "将 alpha 上的 Docker 升级到所选版本",
    );
  } finally {
    await activateLocale("en");
  }
});
