// SPDX-License-Identifier: AGPL-3.0-only

import { expect, it } from "vitest";

import { zhSpacingProblems } from "./zh-spacing.ts";

it("checks both directions around Latin words and digits in translated PO strings", async () => {
  const po = `
msgid "Spacing"
msgstr ""
"添加DNS，端口8080可用。"

msgid "Good"
msgstr "添加 DNS，端口 8080 可用。"

msgid "Literal bracket"
msgstr "请查看 {name}，然后重试。"
`;
  const problems = await zhSpacingProblems(po);
  expect(problems).toEqual([
    expect.stringMatching(/^Spacing needs a space at “加D”/),
    expect.stringContaining("口8"),
    expect.stringContaining("0可"),
  ]);
  expect(await zhSpacingProblems(po, new Map([["Spacing", new Set(["加D"])]]))).toEqual(problems.slice(1));
});
