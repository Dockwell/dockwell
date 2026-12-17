// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { FirewallService, type Server, type SshKey } from "@dockwell/api";
import { Button, Callout, SegmentedControl, SelectField, Switch, TextField } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";
import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import "../servers/SshTools.css";
import type { FleetActionSearch } from "./actionKind";

type Mode = "replace" | "add" | "remove";

export async function publicKeyLabel(text: string) {
  const [type, body] = text.trim().split(/\s+/);
  if (
    !type ||
    !body ||
    !/^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh.com)$/.test(
      type,
    ) ||
    /[\r\n\0]/.test(text.trim()) ||
    text.includes("PRIVATE KEY")
  )
    return "";
  try {
    const binary = atob(body);
    const bytes = Uint8Array.from(binary, (c) => c.charCodeAt(0));
    const view = new DataView(bytes.buffer);
    if (view.getUint32(0) !== type.length || binary.slice(4, 4 + type.length) !== type) return "";
    if (type === "ssh-ed25519" && (view.getUint32(4 + type.length) !== 32 || bytes.length !== 8 + type.length + 32))
      return "";
    if (type === "ssh-rsa") {
      const offset = 8 + type.length + view.getUint32(4 + type.length);
      const n = view.getUint32(offset);
      const first = bytes[offset + 4] === 0 ? 1 : 0;
      if (n - first < 256 || (n - first === 256 && (bytes[offset + 4 + first] ?? 0) < 128)) return "";
    }
    const digest = await crypto.subtle.digest("SHA-256", bytes);
    return `${type} SHA256:${btoa(String.fromCharCode(...new Uint8Array(digest))).replace(/=+$/, "")}`;
  } catch {
    return "";
  }
}

export function usePublicKey(initial = "") {
  const { t } = useLingui();
  const [value, setValue] = useState(initial);
  const [problem, setProblem] = useState("");
  function update(raw: string) {
    const privateKey = raw.includes("PRIVATE KEY") || raw.startsWith("PuTTY-User-Key-File");
    setProblem(privateKey ? t`This is a private key. Paste the public key instead.` : "");
    setValue(privateKey ? "" : raw.trim());
  }
  const checked = useQuery({
    queryKey: ["sshFingerprint", value],
    queryFn: () => publicKeyLabel(value),
    enabled: !!value,
    gcTime: 0,
  });
  const invalid = !!value && checked.isSuccess && !checked.data;
  const field = (
    <div className="ssh-sheet">
      <TextField
        mono
        label={t`OpenSSH public key`}
        placeholder="ssh-ed25519 …"
        autoComplete="off"
        value={value}
        maxLength={16384}
        onChange={(e) => update(e.target.value)}
        onPaste={(e) => {
          e.preventDefault();
          update(e.clipboardData.getData("text"));
        }}
        error={
          problem ||
          (invalid ? t`Choose an Ed25519, ECDSA, FIDO or RSA public key of at least 2048 bits for RSA.` : undefined)
        }
      />
      <input
        type="file"
        aria-label={t`Choose a public key file`}
        accept=".pub"
        onChange={async (e) => {
          const file = e.target.files?.[0];
          if (!file) return;
          if (!file.name.endsWith(".pub") || file.size > 16384) {
            setValue("");
            setProblem(t`Choose a .pub file up to 16 KiB.`);
            return;
          }
          update(await file.text());
        }}
      />
      {checked.data ? <code>{checked.data}</code> : null}
    </div>
  );
  return { field, value: checked.data ? value : "", clear: () => update("") };
}

export function useRotation(servers: Server[], search: FleetActionSearch, single: boolean) {
  const { t } = useLingui();
  const client = createClient(FirewallService, useTransport());
  const [mode, setMode] = useState<Mode>(search.remove ? "remove" : search.key && !search.replace ? "add" : "replace");
  const [selected, setAccount] = useState(search.account ?? "");
  const [old, setOld] = useState(search.replace ?? search.remove ?? "");
  const [keep, setKeep] = useState(search.keep ?? "");
  const [missing, setMissing] = useState(search.missing ?? false);
  const [password, setPassword] = useState(search.password ?? false);
  const pasted = usePublicKey(search.key);
  const ids = servers.map((s) => s.id);
  const accounts = useQuery({
    queryKey: ["rotationAccounts", ids],
    enabled: !!ids.length,
    retry: false,
    queryFn: ({ signal }) =>
      Promise.allSettled(
        ids.map(async (serverId) => (await client.listServerSshKeys({ serverId }, { signal })).accounts),
      ),
  });
  const counts = new Map<string, number>();
  for (const list of accounts.data ?? [])
    if (list.status === "fulfilled") for (const name of list.value) counts.set(name, (counts.get(name) ?? 0) + 1);
  const choices = [...counts].sort(
    ([a, x], [b, y]) => Number(a === "root") - Number(b === "root") || y - x || a.localeCompare(b),
  );
  const account = selected || choices[0]?.[0] || "";
  const keys = useQuery({
    queryKey: ["rotationKeys", ids, account],
    enabled: !!account && !!accounts.data,
    retry: false,
    queryFn: ({ signal }) =>
      Promise.allSettled(
        servers.map(async (s, i) => {
          const list = accounts.data?.[i];
          return list?.status === "fulfilled" && list.value.includes(account)
            ? { name: s.name, read: await client.listServerSshKeys({ serverId: s.id, account }, { signal }) }
            : undefined;
        }),
      ),
  });
  const all = new Map<string, { key: SshKey; count: number }>();
  const failed = servers.filter(
    (_, i) => accounts.data?.[i]?.status === "rejected" || keys.data?.[i]?.status === "rejected",
  );
  const rows = (keys.data ?? []).flatMap((row) => (row.status === "fulfilled" && row.value ? [row.value] : []));
  for (const row of rows) {
    const seen = new Set<string>();
    for (const key of row?.read.keys ?? []) {
      if (seen.has(key.fingerprint)) continue;
      seen.add(key.fingerprint);
      all.set(key.fingerprint, { key, count: (all.get(key.fingerprint)?.count ?? 0) + 1 });
    }
  }
  const total = ids.length;
  const options = [...all].map(([value, { key, count }]) => ({
    value,
    label: [key.comment || key.type, value, t`on ${count} of ${total} servers`].join(" · "),
  }));
  const remove = old || options[0]?.value || "";
  const others = options.filter((k) => k.value !== remove && !all.get(k.value)?.key.options.length);
  const kept = keep || others[0]?.value || "";
  const passwordRoute = mode === "remove" && single && total === 1 && password;
  const ready =
    counts.has(account) &&
    keys.isSuccess &&
    (mode === "add" || all.has(remove)) &&
    (mode === "remove" ? passwordRoute || others.some((k) => k.value === kept) : !!pasted.value);
  const request = {
    account,
    replace: mode === "replace" ? remove : "",
    remove: mode === "remove" ? remove : "",
    keep: mode === "remove" && !passwordRoute ? kept : "",
    publicKey: mode !== "remove" ? pasted.value : "",
    addWhereMissing: mode === "replace" && missing,
    passwordRoute,
    summary: search.summary ?? "",
  };
  const field = (
    <div className="ssh-sheet">
      <SelectField
        label={t`Account`}
        value={account}
        options={choices.map(([value, count]) => ({
          value,
          label: `${value} · ${t`on ${count} of ${total} servers`}`,
        }))}
        onChange={(e) => {
          setAccount(e.target.value);
          setOld("");
          setKeep("");
        }}
      />
      <SegmentedControl<Mode>
        label={t`Key action`}
        size="sm"
        value={mode}
        onChange={setMode}
        options={[
          { value: "replace", label: t`Replace` },
          { value: "add", label: t`Add` },
          { value: "remove", label: t`Remove` },
        ]}
      />
      {failed.length ? (
        <Callout tone="critical">
          {t`Couldn't read the SSH accounts or keys.`} {failed.map((s) => s.name).join(", ")}{" "}
          <Button
            onClick={async () => {
              await accounts.refetch();
              await keys.refetch();
            }}
          >{t`Retry`}</Button>
        </Callout>
      ) : null}
      {mode !== "add" ? (
        options.length ? (
          <SelectField
            label={t`Old key`}
            options={options}
            value={remove}
            onChange={(e) => {
              setOld(e.target.value);
              setKeep("");
            }}
          />
        ) : keys.isSuccess ? (
          <span>{t`No authorized keys for this account.`}</span>
        ) : null
      ) : null}
      {mode === "remove" && !passwordRoute ? (
        <SelectField label={t`Key to keep`} options={others} value={kept} onChange={(e) => setKeep(e.target.value)} />
      ) : null}
      {mode === "remove" && single && total === 1 ? (
        <Switch label={t`Verify password sign-in instead`} checked={password} onChange={setPassword} />
      ) : null}
      {mode !== "remove" ? pasted.field : null}
      {mode === "replace" ? (
        <Switch label={t`Grant new access on servers without the old key`} checked={missing} onChange={setMissing} />
      ) : null}
      {rows.map((s) =>
        s?.read.addOnly ? (
          <small key={s.name}>
            {s.name} · {t`Add only`} · {s.read.addOnly}
          </small>
        ) : null,
      )}
    </div>
  );
  return { field, request, ready, forceCanary: mode !== "add" };
}
