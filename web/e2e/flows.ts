// SPDX-License-Identifier: AGPL-3.0-only

// The panel's flows that sign-in.ts runs once it's signed in, on the fake Docker
// Engine: every *-flow.ts in this folder that exports a flow, in the order each
// one's order puts it. A new flow is a new file, so pull requests that each add
// one don't edit a list they share, and don't conflict there
// (docs/adr/0051-files-that-merge-without-conflicts.md).

import { readdirSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

import type { Browser, BrowserContext, Locator, Page } from "playwright-core";

import type { DockerProbe } from "./docker-probe.ts";

/** What sign-in.ts gives every flow: each takes what it needs. */
export interface FlowRun {
  /** The panel's address. */
  origin: string;
  /** Reports each step. */
  step: (what: string) => void;
  /** Saves screenshots of a screen, if the run was asked to. */
  shoot: (page: Page, name: string, focus?: Locator) => Promise<void>;
  browser: Browser;
  context: BrowserContext;
  /** Says what the fake Docker Engine runs. */
  docker: DockerProbe;
  /** The fake Docker Engine's socket. */
  socket: string;
  /** The dockwell binary, and the data directory it runs on. */
  bin: string;
  data: string;
  /** The environment the binary runs with. */
  env: NodeJS.ProcessEnv;
  /** The directory the control plane reads more catalog entries from. */
  catalogDir: string;
  /** The folder the agent reads containers' cgroups from, laid out as /sys/fs/cgroup (#797). */
  cgroups: string;
  /** Stops a container on the fake engine, as someone at the server would. */
  stopByHand: (id: string) => Promise<void>;
  /** Makes Docker stop answering, and returns what makes it answer again. */
  hangDocker: () => () => void;
  /** Freezes the control plane with its connections open, and returns what thaws it. */
  freezeControlPlane: () => () => void;
}

/**
 * How many runners the flows are dealt to in CI ("Panel end to end (n of SHARDS)"). Changing it
 * renames those checks, so change the workflow's matrix and name in the same step.
 */
export const SHARDS = 3;

/** What a *-flow.ts exports for sign-in.ts to run. */
export interface Flow {
  /** Where it runs among the others, lowest first; flows with the same order run by file name. */
  order: number;
  /**
   * The CI runner it runs on, from 1 to SHARDS. Each runner signs in afresh and runs only its
   * flows, in their order, so a flow that reads what another leaves (the second server the health
   * flow adds, the apps the catalog flow installs) is in that flow's shard. flows.test.ts fails
   * for a flow with none; `node web/e2e/flows.ts` lists each shard's flows.
   */
  shard: number;
  run: (page: Page, run: FlowRun) => Promise<void>;
}

/** Every *-flow.ts in this folder with its flow, in the order they run. */
export async function loadFlows(): Promise<{ file: string; name: string; flow: Flow }[]> {
  const dir = dirname(fileURLToPath(import.meta.url));
  const flows: { file: string; name: string; flow: Flow }[] = [];
  for (const file of readdirSync(dir).filter((name) => name.endsWith("-flow.ts"))) {
    const module = (await import(pathToFileURL(join(dir, file)).href)) as { flow?: Flow };
    if (!module.flow) {
      throw new Error(`${file} exports no flow, so sign-in.ts can't run it. Export one, as settings-flow.ts does.`);
    }
    flows.push({ file, name: file.replace(/-flow\.ts$/, ""), flow: module.flow });
  }
  return flows.sort((a, b) => a.flow.order - b.flow.order || a.file.localeCompare(b.file));
}

/**
 * Runs the flows in this folder, in order: the ones named (--flow a,b), or the ones in a shard, or every one.
 * Each flow's time is reported, so a shard that has grown shows which flow did it.
 */
export async function runFlows(page: Page, run: FlowRun, only?: string, shard?: number): Promise<void> {
  const named = only?.split(",");
  const flows = (await loadFlows()).filter(
    ({ name, flow }) => (!named || named.includes(name)) && (shard === undefined || flow.shard === shard),
  );
  const unknown = named?.filter((one) => !flows.some(({ name }) => name === one));
  if (unknown && unknown.length > 0) throw new Error(`Unknown e2e flow ${unknown.join(", ")}`);
  if (shard !== undefined && flows.length === 0) {
    throw new Error(`No e2e flow is in shard ${shard}. Shards run from 1 to ${SHARDS}.`);
  }
  run.step(
    `flows${shard === undefined ? "" : ` (shard ${shard} of ${SHARDS})`}: ${flows.map(({ name }) => name).join(", ")}`,
  );
  const times: string[] = [];
  for (const { name, flow } of flows) {
    const started = Date.now();
    await flow.run(page, run);
    const seconds = Math.round((Date.now() - started) / 1000);
    times.push(`${name} ${seconds}s`);
    run.step(`flow ${name} took ${seconds}s`);
  }
  run.step(`flow times: ${times.join(", ")}`);
}

// node web/e2e/flows.ts: which flows each shard runs, in order.
if (process.argv[1] !== undefined && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const flows = await loadFlows();
  for (let shard = 1; shard <= SHARDS; shard++) {
    const names = flows.filter(({ flow }) => flow.shard === shard).map(({ name }) => name);
    console.log(`shard ${shard} of ${SHARDS}: ${names.length} flows\n  ${names.join("\n  ")}`);
  }
  const loose = flows.filter(({ flow }) => !(Number.isInteger(flow.shard) && flow.shard >= 1 && flow.shard <= SHARDS));
  if (loose.length > 0) {
    console.error(`in no shard: ${loose.map(({ name }) => name).join(", ")}`);
    process.exitCode = 1;
  }
}
