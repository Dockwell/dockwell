// SPDX-License-Identifier: AGPL-3.0-only

/**
 * The available version split where it starts to differ from the installed one,
 * at the start of the part that changed, so "3.0.13-0ubuntu3.5" against
 * "3.0.13-0ubuntu3.4" shows its last part as what's new.
 */
export function splitVersion(installed: string, available: string): [same: string, changed: string] {
  if (!installed) return ["", available];
  let i = 0;
  while (i < installed.length && i < available.length && installed[i] === available[i]) i++;
  while (i > 0 && !/[.\-~+:]/.test(available[i - 1] ?? "")) i--;
  return [available.slice(0, i), available.slice(i)];
}

const SEMVER = /^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$/;

/** Whether v is a release's version, as semver has them, and not a development build's. */
export function isRelease(v: string): boolean {
  const s = v.trim();
  return SEMVER.test(s) && !s.endsWith("dev");
}

/** Orders two release versions as semver does, a release after its pre-releases. */
export function compareVersions(a: string, b: string): number {
  const ma = SEMVER.exec(a.trim());
  const mb = SEMVER.exec(b.trim());
  if (!ma || !mb) return a.localeCompare(b);
  for (let i = 1; i <= 3; i++) {
    const d = Number(ma[i]) - Number(mb[i]);
    if (d !== 0) return Math.sign(d);
  }
  const pa = ma[4] ?? "";
  const pb = mb[4] ?? "";
  if (pa === pb) return 0;
  if (!pa) return 1;
  if (!pb) return -1;
  const xa = pa.split(".");
  const xb = pb.split(".");
  for (let i = 0; i < Math.min(xa.length, xb.length); i++) {
    const x = xa[i] ?? "";
    const y = xb[i] ?? "";
    const nx = /^\d+$/.test(x);
    const ny = /^\d+$/.test(y);
    if (nx && ny && Number(x) !== Number(y)) return Math.sign(Number(x) - Number(y));
    if (nx !== ny) return nx ? -1 : 1;
    if (!nx && x !== y) return x < y ? -1 : 1;
  }
  return Math.sign(xa.length - xb.length);
}
