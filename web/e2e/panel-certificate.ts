// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";

// A certificate for the panel's domain, made for this run and put where the
// control plane keeps the one it gets from its CA, so it asks no CA for one:
// the key and then the certificate, as it caches them. It lasts ten years, so
// nothing tries to renew it.
export function seedCertificate(data: string, domain: string): string {
  const dir = join(data, "control", "acme");
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  const key = join(data, "panel.key");
  const cert = join(data, "panel.crt");
  execFileSync(
    "openssl",
    [
      "req",
      "-x509",
      "-newkey",
      "ec",
      "-pkeyopt",
      "ec_paramgen_curve:prime256v1",
      "-nodes",
      "-keyout",
      key,
      "-out",
      cert,
      "-days",
      "3650",
      "-subj",
      `/CN=${domain}`,
      "-addext",
      `subjectAltName=DNS:${domain}`,
    ],
    { stdio: "ignore" },
  );
  writeFileSync(join(dir, domain), readFileSync(key, "utf8") + readFileSync(cert, "utf8"), { mode: 0o600 });
  // Its key's SHA-256, as Chromium takes it to trust this one certificate and no other.
  const spki = execFileSync("openssl", ["x509", "-in", cert, "-pubkey", "-noout"]);
  const der = execFileSync("openssl", ["pkey", "-pubin", "-outform", "der"], { input: spki });
  rmSync(key);
  rmSync(cert);
  return createHash("sha256").update(der).digest("base64");
}
