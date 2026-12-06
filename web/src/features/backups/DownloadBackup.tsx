// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { type Backup, BackupService, BackupState, downloadBackupURL, StepUpAction } from "@dockwell/api";
import { Button, Callout, Sheet } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useEffect, useId, useMemo, useRef, useState } from "react";

import { sentence } from "../../lib/errors";
import { useMay } from "../auth/may";
import { stepUp } from "../auth/stepUp";
import { CopyCommand } from "../system/CopyCommand";

export type BackupDownloadCopy = "server" | "sealed";

/** Each available copy has its own action, confirmation and request. */
export function backupDownloadCopies(backup: Backup): BackupDownloadCopy[] {
  const copies: BackupDownloadCopy[] = [];
  if (backup.state === BackupState.DONE) {
    if (backup.downloadableOnServer) copies.push("server");
    if (backup.downloadableOffSite) copies.push("sealed");
  }
  return copies;
}

function useDownloadError() {
  const { t } = useLingui();
  return (message: string) => {
    switch (message) {
      case "this backup's server copy is gone. Download the sealed copy instead":
        return t`This backup's server copy is gone. Download the sealed copy instead.`;
      case "this backup has no copy left to download. Choose another backup":
        return t`This backup has no copy left to download. Choose another backup.`;
      case "the server is disconnected. Download the sealed copy or try again when the server reconnects":
        return t`The server is disconnected. Download the sealed copy or try again when the server reconnects.`;
      case "the server is disconnected. Try again when it reconnects":
        return t`The server is disconnected. Try again when it reconnects.`;
      case "the destination no longer holds this backup. Download the server copy instead":
        return t`The destination no longer holds this backup. Download the server copy instead.`;
      case "the destination no longer holds this backup. Choose another backup":
        return t`The destination no longer holds this backup. Choose another backup.`;
      case "the server copy doesn't match its fingerprint. Download the sealed copy or take a new backup":
        return t`The server copy doesn't match its fingerprint. Download the sealed copy or take a new backup.`;
      case "the server copy doesn't match its fingerprint. Take a new backup":
        return t`The server copy doesn't match its fingerprint. Take a new backup.`;
      case "the server is transferring other files. Try again when one finishes":
        return t`The server is transferring other files. Try again when one finishes.`;
      case "the destination couldn't send this backup. Check the connection in Backup settings, then try again":
        return t`The destination couldn't send this backup. Check the connection in Backup settings, then try again.`;
      case "the backup download stopped before it finished. Try downloading it again":
        return t`The backup download stopped before it finished. Try downloading it again.`;
      default:
        return sentence(new Error(message));
    }
  };
}

export function useBackupDownload() {
  const { t } = useLingui();
  const transport = useTransport();
  const client = useMemo(() => createClient(BackupService, transport), [transport]);
  const may = useMay()(BackupService.method.downloadBackup);
  const [selection, setSelection] = useState<{ backup: Backup; copy: BackupDownloadCopy }>();
  const [confirming, setConfirming] = useState(false);
  const [downloadId, setDownloadId] = useState("");
  const [error, setError] = useState("");
  const [reason, setReason] = useState("");
  const frame = useRef<HTMLIFrameElement>(null);
  const target = useId();
  const errorWords = useDownloadError();
  const label = (copy: BackupDownloadCopy) => (copy === "sealed" ? t`Download sealed copy` : t`Download`);
  const close = () => {
    setDownloadId("");
    setSelection(undefined);
  };
  const choose = (backup: Backup, copy: BackupDownloadCopy) => {
    setError("");
    setReason("");
    setSelection({ backup, copy });
  };
  const backupId = selection?.backup.id ?? "";
  const status = useQuery(
    BackupService.method.getBackupDownload,
    { id: backupId, downloadId },
    { enabled: Boolean(selection && downloadId), refetchInterval: (query) => (query.state.data?.done ? false : 1500) },
  );

  useEffect(() => {
    const result = status.data;
    if (!result?.done || !downloadId) return;
    setDownloadId("");
    if (result.error) {
      setError(result.error);
      setReason(result.reason);
    } else {
      setSelection(undefined);
    }
  }, [downloadId, status.data]);

  useEffect(() => {
    if (!backupId || reason !== "backup_copy_changed") return;
    let current = true;
    void client
      .getBackup({ id: backupId })
      .then(({ backup }) => {
        if (current && backup) setSelection((value) => (value?.backup.id === backupId ? { ...value, backup } : value));
      })
      .catch(() => {});
    return () => {
      current = false;
    };
  }, [backupId, client, reason]);

  const download = async () => {
    if (!selection || confirming || downloadId || !may.allowed) return;
    setConfirming(true);
    setError("");
    setReason("");
    let form: HTMLFormElement | undefined;
    try {
      // The proof names the copy too, as the server checks it (DownloadProofTarget in backups/download.go).
      const sealed = selection.copy === "sealed";
      const proof = await stepUp(
        transport,
        StepUpAction.DOWNLOAD_BACKUP,
        sealed ? `${selection.backup.id}#sealed` : selection.backup.id,
      );
      const attempt = crypto.randomUUID().replaceAll("-", "");
      // Native attachment handling streams straight to the browser's download manager.
      form = document.createElement("form");
      form.hidden = true;
      form.method = "POST";
      form.action = downloadBackupURL({ id: selection.backup.id });
      form.target = target;
      for (const [name, value] of Object.entries({
        proof,
        sealed: String(sealed),
        download_id: attempt,
      })) {
        const input = document.createElement("input");
        input.type = "hidden";
        input.name = name;
        input.value = value;
        form.append(input);
      }
      document.body.append(form);
      setDownloadId(attempt);
      form.submit();
    } catch (err) {
      setDownloadId("");
      setError(sentence(err));
    } finally {
      form?.remove();
      setConfirming(false);
    }
  };
  const reportRefusal = () => {
    const response = frame.current?.contentDocument?.body?.textContent;
    if (!downloadId || !response) return;
    try {
      const result: { message?: string; details?: { "@type": string; reason?: string }[] } = JSON.parse(response);
      if (!result.message) throw new Error("Missing download refusal");
      setError(result.message);
      setReason(
        result.details?.find((detail) => detail["@type"] === "type.googleapis.com/google.rpc.ErrorInfo")?.reason ?? "",
      );
    } catch {
      setError(t`The download couldn't start. Try again.`);
    }
    setDownloadId("");
  };
  const alternate = selection?.copy === "sealed" ? "server" : "sealed";
  const offerAlternate =
    selection &&
    (reason === "backup_copy_changed" || reason === "backup_fingerprint_mismatch") &&
    backupDownloadCopies(selection.backup).includes(alternate);
  const filename = selection?.backup.downloadName ?? "";
  const command = filename
    ? `dockwell open-backup ${filename}.sealed --passphrase-file passphrase.txt --output ${filename}`
    : "";
  const dialog = (
    <>
      <iframe title={t`Backup download`} name={target} ref={frame} onLoad={reportRefusal} hidden />
      {selection ? (
        <Sheet
          open
          compact
          title={label(selection.copy)}
          onClose={close}
          footer={
            <>
              <Button variant="ghost" disabled={confirming} onClick={close}>
                {downloadId ? <Trans>Close</Trans> : <Trans>Cancel</Trans>}
              </Button>
              <Button
                icon="download"
                variant="primary"
                loading={confirming || Boolean(downloadId)}
                onClick={() => void download()}
              >
                {downloadId ? <Trans>Downloading</Trans> : <Trans>Confirm with passkey</Trans>}
              </Button>
            </>
          }
        >
          {error ? (
            <Callout
              tone="critical"
              actions={
                offerAlternate ? (
                  <Button variant="secondary" size="sm" onClick={() => choose(selection.backup, alternate)}>
                    {label(alternate)}
                  </Button>
                ) : undefined
              }
            >
              {errorWords(error)}
            </Callout>
          ) : null}
          {selection.copy === "sealed" ? (
            <>
              <Callout title={t`Open a sealed copy`}>
                <Trans>
                  Save the original passphrase in <code>passphrase.txt</code> beside the download.
                </Trans>
              </Callout>
              {command ? <CopyCommand command={command} /> : null}
            </>
          ) : (
            <Callout title={t`Download an unencrypted copy`}>
              <Trans>This file contains the app's data.</Trans>
            </Callout>
          )}
        </Sheet>
      ) : null}
    </>
  );
  return { choose, dialog, label, may };
}
