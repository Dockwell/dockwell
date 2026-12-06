// SPDX-License-Identifier: AGPL-3.0-only

import { readFile } from "node:fs/promises";
import { formatter } from "@lingui/format-po";

const cjk = "[\\p{Script=Han}\\p{Script=Hiragana}\\p{Script=Katakana}\\p{Script=Hangul}\\p{Script=Bopomofo}]";
const latinOrDigit = "[\\p{Script=Latin}\\p{Decimal_Number}]";
const touching = new RegExp(`(?<=${cjk})${latinOrDigit}|(?<=${latinOrDigit})${cjk}`, "gu");

// An exception is one catalog ID and one adjacent pair, for example within an
// official name. It leaves other boundaries in the same translation checked.
const exceptions: ReadonlyMap<string, ReadonlySet<string>> = new Map();

export async function zhSpacingProblems(
  source: string,
  allow: ReadonlyMap<string, ReadonlySet<string>> = exceptions,
): Promise<string[]> {
  const catalog = await formatter({ origins: false }).parse(source, {
    locale: "zh-CN",
    sourceLocale: "en",
    filename: "src/locales/zh-CN/messages.po",
  });
  const problems: string[] = [];
  for (const [id, entry] of Object.entries(catalog)) {
    const translation = entry.translation ?? "";
    for (const match of translation.matchAll(touching)) {
      const pair = `${Array.from(translation.slice(0, match.index)).at(-1)}${match[0]}`;
      if (!allow.get(id)?.has(pair)) problems.push(`${id} needs a space at “${pair}” in “${translation}”`);
    }
  }
  return problems;
}

if (import.meta.main) {
  const catalog = new URL("../src/locales/zh-CN/messages.po", import.meta.url);
  const problems = await zhSpacingProblems(await readFile(catalog, "utf8"));
  if (problems.length > 0) {
    process.stderr.write(`${problems.join("\n")}\n`);
    process.exitCode = 1;
  }
}
