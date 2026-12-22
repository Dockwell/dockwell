// SPDX-License-Identifier: AGPL-3.0-only

// CI runs the flows on SHARDS runners, each the flows whose `shard` it is. A flow that is in none
// would run nowhere, and CI would stay green, so these fail until each is in one.

import { readdirSync, readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

import { describe, expect, it } from "vitest";

import { SHARDS } from "./flows.ts";

const dir = dirname(fileURLToPath(import.meta.url));
const flowFiles = readdirSync(dir).filter((name) => name.endsWith("-flow.ts"));

/** The shard a flow file's `export const flow` names, or undefined if it names none. */
function shardOf(file: string): number | undefined {
  const source = readFileSync(join(dir, file), "utf8");
  const start = source.indexOf("export const flow");
  if (start < 0) return undefined;
  // The object ends where its run is passed: its order and shard come before that.
  const head = source.slice(start, start + 400);
  const match = /\bshard:\s*(\d+)\s*,/.exec(head);
  return match ? Number(match[1]) : undefined;
}

describe("the flows' shards", () => {
  it("finds the flows", () => {
    expect(flowFiles.length).toBeGreaterThan(50);
  });

  it("puts every flow in one of CI's shards", () => {
    const loose = flowFiles.filter((file) => {
      const shard = shardOf(file);
      return shard === undefined || shard < 1 || shard > SHARDS;
    });
    expect(
      loose,
      `${loose.join(", ")} export no shard from 1 to ${SHARDS}, so no CI runner runs them. Add shard: n beside order, ` +
        "in the shard of the flows it reads state from, or the lightest one. Run node web/e2e/flows.ts to list each shard.",
    ).toEqual([]);
  });

  it("has flows in every shard", () => {
    const used = new Set(flowFiles.map(shardOf));
    for (let shard = 1; shard <= SHARDS; shard++) expect(used.has(shard), `no flow is in shard ${shard}`).toBe(true);
  });

  it("matches the shards CI starts", () => {
    const workflow = readFileSync(join(dir, "../../.github/workflows/ci.yml"), "utf8");
    const job = workflow.slice(workflow.indexOf("\n  e2e:\n"));
    const end = job.indexOf("\n  schema:\n");
    const e2e = job.slice(0, end < 0 ? undefined : end);
    expect(e2e).toContain(`name: Panel end to end (\${{ matrix.shard }} of ${SHARDS})`);
    expect(e2e).toContain(`shard: [${Array.from({ length: SHARDS }, (_, i) => i + 1).join(", ")}]`);
  });
});
